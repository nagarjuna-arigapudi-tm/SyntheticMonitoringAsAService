// Package obs provides self-observability (Prometheus text metrics, health
// endpoints, structured logging) and small HTTP helpers shared by services.
package obs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Registry is a minimal Prometheus metrics registry (counters and gauges).
type Registry struct {
	mu    sync.Mutex
	vals  map[string]float64
	help  map[string]string
	kinds map[string]string
	funcs []func(*Registry)
}

// Default is the process-wide registry.
var Default = NewRegistry()

func NewRegistry() *Registry {
	return &Registry{vals: map[string]float64{}, help: map[string]string{}, kinds: map[string]string{}}
}

func key(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	ks := make([]string, 0, len(labels))
	for k := range labels {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	parts := make([]string, len(ks))
	for i, k := range ks {
		v := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(labels[k])
		parts[i] = fmt.Sprintf(`%s="%s"`, k, v)
	}
	return name + "{" + strings.Join(parts, ",") + "}"
}

// Describe sets help text and type for a metric family.
func (r *Registry) Describe(name, kind, help string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.help[name], r.kinds[name] = help, kind
}

// Add increments a counter.
func (r *Registry) Add(name string, labels map[string]string, v float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vals[key(name, labels)] += v
}

// Set sets a gauge.
func (r *Registry) Set(name string, labels map[string]string, v float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vals[key(name, labels)] = v
}

// ResetFamily removes all series of a family (for gauges rebuilt each scrape).
func (r *Registry) ResetFamily(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.vals {
		if k == name || strings.HasPrefix(k, name+"{") {
			delete(r.vals, k)
		}
	}
}

// OnScrape registers a callback that refreshes gauges before each scrape.
func (r *Registry) OnScrape(f func(*Registry)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.funcs = append(r.funcs, f)
}

// ServeHTTP renders the Prometheus text format.
func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	r.mu.Lock()
	funcs := append([]func(*Registry){}, r.funcs...)
	r.mu.Unlock()
	for _, f := range funcs {
		f(r)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]string, 0, len(r.vals))
	for k := range r.vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	last := ""
	for _, k := range keys {
		fam := k
		if i := strings.IndexByte(k, '{'); i >= 0 {
			fam = k[:i]
		}
		if fam != last {
			if h, ok := r.help[fam]; ok {
				fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", fam, h, fam, r.kinds[fam])
			}
			last = fam
		}
		v := r.vals[k]
		if math.IsInf(v, 0) || math.IsNaN(v) {
			continue
		}
		fmt.Fprintf(w, "%s %g\n", k, v)
	}
}

// SetupLogging configures JSON structured logs.
func SetupLogging(component string) {
	lvl := slog.LevelInfo
	if os.Getenv("SYNMON_LOG_LEVEL") == "debug" {
		lvl = slog.LevelDebug
	}
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl})
	slog.SetDefault(slog.New(h).With("component", component))
}

// WriteJSON writes v as JSON.
func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// Error writes {"error": msg}.
func Error(w http.ResponseWriter, code int, msg string) {
	WriteJSON(w, code, map[string]string{"error": msg})
}

// ReadJSON decodes a request body (max 4 MiB) strictly.
func ReadJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// ReadJSONLoose decodes a body (max 16 MiB) ignoring unknown fields, for
// worker endpoints where orchestrator and workers may be at different versions.
func ReadJSONLoose(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(v)
}

// Health registers /healthz (liveness) and /readyz (readiness via check).
func Health(mux *http.ServeMux, ready func(ctx context.Context) error) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := ready(ctx); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	})
	mux.Handle("GET /metrics", Default)
}

// AccessLog logs requests and counts them.
func AccessLog(next http.Handler) http.Handler {
	Default.Describe("synmon_http_requests_total", "counter", "HTTP requests served")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		route := r.Pattern
		if route == "" {
			route = "unmatched"
		}
		Default.Add("synmon_http_requests_total", map[string]string{"route": route, "code": fmt.Sprint(sw.code)}, 1)
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" && r.URL.Path != "/metrics" {
			slog.Debug("http", "method", r.Method, "path", r.URL.Path, "code", sw.code, "ms", time.Since(start).Milliseconds())
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

// CORS adds permissive CORS headers for the given origin (UI served separately).
func CORS(origin string, next http.Handler) http.Handler {
	if origin == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// TLSConfig builds the server TLS config. With clientCA set, client
// certificates are requested and verified against it (mTLS). Presence of a
// certificate is enforced per route (auth.WorkerAuth with RequireCert), not at
// the handshake, so platform health probes without certificates still work.
func TLSConfig(clientCA string, _ bool) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if clientCA != "" {
		pem, err := os.ReadFile(clientCA)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("no certificates in client CA file")
		}
		cfg.ClientCAs = pool
		cfg.ClientAuth = tls.VerifyClientCertIfGiven
	}
	return cfg, nil
}

// Serve runs an HTTP(S) server until ctx is cancelled, then shuts down gracefully.
func Serve(ctx context.Context, addr string, h http.Handler, certFile, keyFile string, tlsCfg *tls.Config) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, TLSConfig: tlsCfg,
		ReadTimeout: 60 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	errc := make(chan error, 1)
	go func() {
		var err error
		if certFile != "" {
			slog.Info("listening (TLS)", "addr", addr, "mtls", tlsCfg != nil && tlsCfg.ClientCAs != nil)
			err = srv.ListenAndServeTLS(certFile, keyFile)
		} else {
			slog.Info("listening (plain HTTP — use TLS or a TLS-terminating route in production)", "addr", addr)
			err = srv.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
		close(errc)
	}()
	select {
	case <-ctx.Done():
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(c)
	case err := <-errc:
		return err
	}
}
