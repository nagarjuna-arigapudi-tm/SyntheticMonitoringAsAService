package reporter

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/tenancy"
)

// Sample is a fully labelled metric sample ready to push.
type Sample struct {
	Name   string
	Labels map[string]string
	Value  float64
	TsMs   int64
}

// ---------- Prometheus remote write (protobuf + snappy, stdlib only) ----------

func pbVarint(b *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	b.Write(tmp[:n])
}

func pbBytes(b *bytes.Buffer, field int, data []byte) {
	pbVarint(b, uint64(field<<3|2))
	pbVarint(b, uint64(len(data)))
	b.Write(data)
}

// EncodeWriteRequest encodes prometheus.WriteRequest.
func EncodeWriteRequest(samples []Sample) []byte {
	var req bytes.Buffer
	for _, s := range samples {
		var ts bytes.Buffer
		names := make([]string, 0, len(s.Labels)+1)
		lbl := map[string]string{"__name__": s.Name}
		for k, v := range s.Labels {
			if k != "__name__" && v != "" {
				lbl[k] = v
			}
		}
		for k := range lbl {
			names = append(names, k)
		}
		sort.Strings(names) // remote write requires sorted labels
		for _, k := range names {
			var l bytes.Buffer
			pbBytes(&l, 1, []byte(k))
			pbBytes(&l, 2, []byte(lbl[k]))
			pbBytes(&ts, 1, l.Bytes())
		}
		var smp bytes.Buffer
		smp.WriteByte(1<<3 | 1) // field 1, fixed64 (double)
		var f [8]byte
		binary.LittleEndian.PutUint64(f[:], math.Float64bits(s.Value))
		smp.Write(f[:])
		pbVarint(&smp, 2<<3|0) // field 2, varint (int64 ms)
		pbVarint(&smp, uint64(s.TsMs))
		pbBytes(&ts, 2, smp.Bytes())
		pbBytes(&req, 1, ts.Bytes())
	}
	return req.Bytes()
}

// SnappyEncode produces a valid snappy block using literal chunks only.
// Remote-write payloads are small; compression ratio is not the goal here,
// format compatibility (and zero dependencies) is.
func SnappyEncode(src []byte) []byte {
	var out bytes.Buffer
	pbVarint(&out, uint64(len(src)))
	for len(src) > 0 {
		n := len(src)
		if n > 65536 {
			n = 65536
		}
		l := n - 1
		switch {
		case l < 60:
			out.WriteByte(byte(l << 2))
		case l < 1<<8:
			out.WriteByte(60 << 2)
			out.WriteByte(byte(l))
		default:
			out.WriteByte(61 << 2)
			out.WriteByte(byte(l))
			out.WriteByte(byte(l >> 8))
		}
		out.Write(src[:n])
		src = src[n:]
	}
	return out.Bytes()
}

// ---------- OTLP/HTTP JSON ----------

func otlpPayload(samples []Sample) []byte {
	type kv struct {
		Key   string            `json:"key"`
		Value map[string]string `json:"value"`
	}
	type dp struct {
		AsDouble     float64 `json:"asDouble"`
		TimeUnixNano string  `json:"timeUnixNano"`
		Attributes   []kv    `json:"attributes"`
	}
	byName := map[string][]dp{}
	var order []string
	for _, s := range samples {
		if _, ok := byName[s.Name]; !ok {
			order = append(order, s.Name)
		}
		attrs := make([]kv, 0, len(s.Labels))
		keys := make([]string, 0, len(s.Labels))
		for k := range s.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			attrs = append(attrs, kv{k, map[string]string{"stringValue": s.Labels[k]}})
		}
		byName[s.Name] = append(byName[s.Name], dp{s.Value, strconv.FormatInt(s.TsMs*1e6, 10), attrs})
	}
	metrics := make([]map[string]any, 0, len(order))
	for _, n := range order {
		metrics = append(metrics, map[string]any{"name": n, "gauge": map[string]any{"dataPoints": byName[n]}})
	}
	b, _ := json.Marshal(map[string]any{"resourceMetrics": []any{map[string]any{
		"resource":     map[string]any{"attributes": []kv{{"service.name", map[string]string{"stringValue": "synmon-aas"}}}},
		"scopeMetrics": []any{map[string]any{"scope": map[string]string{"name": "synmon-aas"}, "metrics": metrics}},
	}}})
	return b
}

// ---------- pushing ----------

// Creds are resolved sink credentials.
type Creds struct{ Username, Password, Token string }

// Pusher sends samples to sinks.
type Pusher struct {
	HTTP     *http.Client
	Insecure *http.Client
	// Guarded clients refuse private, loopback and link-local addresses at
	// connect time (after DNS, so re-pointing a name does not help). Used for
	// tenants that may push only to public endpoints.
	Guarded         *http.Client
	GuardedInsecure *http.Client
	FileDir         string // base directory for file sinks
	fileMu          sync.Mutex
}

type ctxGuard struct{}

// WithEgressGuard makes Push use the guarded clients and refuse file sinks.
func WithEgressGuard(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxGuard{}, true)
}

func guarded(ctx context.Context) bool { v, _ := ctx.Value(ctxGuard{}).(bool); return v }

// ErrPrivateDestination is returned when a guarded push would reach a
// non-public address.
var ErrPrivateDestination = errors.New("sink resolves to a private, loopback or link-local address, which this ORG may not push to")

// NewPusher builds a pusher with sane timeouts.
func NewPusher(fileDir string) *Pusher {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	itr := tr.Clone()
	itr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in per sink for lab endpoints
	gd := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); ip == nil || tenancy.PrivateIP(ip) {
			return ErrPrivateDestination
		}
		return nil
	}}
	gtr := tr.Clone()
	gtr.Proxy = nil // a proxy would hide the real destination
	gtr.DialContext = gd.DialContext
	gitr := gtr.Clone()
	gitr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in per sink
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Pusher{HTTP: &http.Client{Timeout: 15 * time.Second, Transport: tr},
		Insecure:        &http.Client{Timeout: 15 * time.Second, Transport: itr},
		Guarded:         &http.Client{Timeout: 15 * time.Second, Transport: gtr, CheckRedirect: noRedirect},
		GuardedInsecure: &http.Client{Timeout: 15 * time.Second, Transport: gitr, CheckRedirect: noRedirect},
		FileDir:         fileDir}
}

// Push sends samples to one sink.
func (p *Pusher) Push(ctx context.Context, sink model.Sink, c Creds, samples []Sample) error {
	if len(samples) == 0 {
		return nil
	}
	switch sink.Type {
	case "file":
		if guarded(ctx) {
			return errors.New("file sinks are not available to this ORG")
		}
		return p.writeFile(sink, samples)
	case "prometheus_remote_write":
		body := SnappyEncode(EncodeWriteRequest(samples))
		return p.post(ctx, sink, c, sink.URL, body, map[string]string{
			"Content-Type": "application/x-protobuf", "Content-Encoding": "snappy",
			"X-Prometheus-Remote-Write-Version": "0.1.0", "User-Agent": "synmon-aas-reporter"})
	case "otlp":
		u := sink.URL
		if !strings.HasSuffix(u, "/v1/metrics") {
			u = strings.TrimRight(u, "/") + "/v1/metrics"
		}
		return p.post(ctx, sink, c, u, otlpPayload(samples), map[string]string{"Content-Type": "application/json"})
	}
	return fmt.Errorf("unknown sink type %q", sink.Type)
}

func (p *Pusher) post(ctx context.Context, sink model.Sink, c Creds, url string, body []byte, hdr map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for k, v := range sink.Headers {
		req.Header.Set(k, v)
	}
	if sink.Auth != nil {
		switch sink.Auth.Type {
		case "basic":
			req.SetBasicAuth(c.Username, c.Password)
		case "bearer":
			req.Header.Set("Authorization", "Bearer "+c.Token)
		case "header":
			req.Header.Set(sink.Auth.HeaderName, c.Token)
		}
	}
	hc := p.HTTP
	if sink.TLSSkip {
		hc = p.Insecure
	}
	if guarded(ctx) {
		hc = p.Guarded
		if sink.TLSSkip {
			hc = p.GuardedInsecure
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s %s", sink.Type, url, resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (p *Pusher) writeFile(sink model.Sink, samples []Sample) error {
	name := sink.Path
	if name == "" {
		name = "metrics.jsonl"
	}
	// Confine debug files to the configured directory.
	path := filepath.Join(p.FileDir, filepath.Clean("/"+name))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	p.fileMu.Lock()
	defer p.fileMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, s := range samples {
		if err := enc.Encode(map[string]any{"ts": s.TsMs, "name": s.Name, "value": s.Value, "labels": s.Labels}); err != nil {
			return err
		}
	}
	return nil
}
