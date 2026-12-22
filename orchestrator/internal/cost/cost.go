// Package cost implements cost tracking for the components of the offering.
//
// Pricing model (all configurable in the pricing catalog):
//
//	VM   hourly = instanceType price/hour + Σ disk GB × disk class price / 730
//	OSE  hourly = replicas × (CPU cores × core-hour price + memory GiB × GiB-hour price)
//	              + Σ PVC GB × storage class price / 730
//	EKS / GKE / AKS / K8S (managed Kubernetes on public cloud): same formula
//	              with the per-provider rates in "k8s" (requested vCPU / GiB,
//	              e.g. Fargate, GKE Autopilot or an effective node rate)
//
// Every running component registers itself as a Resource (orchestrator
// services through SYNMON_SELF_RESOURCE, monitoring-center workers through
// their poll). Accumulated cost integrates hourly cost over the time each
// resource was running inside the requested window.
package cost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/version"
)

// HoursPerMonth converts monthly storage prices to hourly.
const HoursPerMonth = 730.0

// Pricing is the price catalog.
type Pricing struct {
	// ConfigVersion: 1 = before cloud kinds (no "k8s" section), 2 = release 0.2.
	ConfigVersion int    `json:"configVersion,omitempty"`
	Currency      string `json:"currency"`
	VM            struct {
		InstanceTypes map[string]float64 `json:"instanceTypes"` // price per hour
		Disk          map[string]float64 `json:"disk"`          // price per GB-month by disk class
	} `json:"vm"`
	OSE struct {
		CPUCoreHour   float64            `json:"cpuCoreHour"`
		MemoryGiBHour float64            `json:"memoryGiBHour"`
		Storage       map[string]float64 `json:"storage"` // price per GB-month by storage class
	} `json:"ose"`
	// K8s holds per-provider rates for managed Kubernetes: eks, gke, aks, k8s.
	K8s map[string]ContainerRates `json:"k8s,omitempty"`
}

// ContainerRates prices requested container resources.
type ContainerRates struct {
	CPUCoreHour   float64            `json:"cpuCoreHour"`
	MemoryGiBHour float64            `json:"memoryGiBHour"`
	Storage       map[string]float64 `json:"storage,omitempty"` // per GB-month by storage class
}

// IsKind reports whether kind is priced by the catalog.
func IsKind(kind string) bool {
	switch kind {
	case "vm", "ose", "eks", "gke", "aks", "k8s":
		return true
	}
	return false
}

// DefaultPricing is a placeholder catalog; replace it with your internal rates.
func DefaultPricing() *Pricing {
	p := &Pricing{ConfigVersion: version.Config, Currency: "USD"}
	p.VM.InstanceTypes = map[string]float64{"small-2c4g": 0.048, "medium-4c8g": 0.096, "large-8c16g": 0.192, "xlarge-16c32g": 0.384}
	p.VM.Disk = map[string]float64{"standard": 0.045, "ssd": 0.10}
	p.OSE.CPUCoreHour, p.OSE.MemoryGiBHour = 0.031, 0.004
	p.OSE.Storage = map[string]float64{"standard": 0.06, "ssd": 0.12}
	// Placeholder on-demand list prices (USD, 2026): EKS on Fargate, GKE
	// Autopilot, AKS effective D-series node rate. Replace with your rates.
	p.K8s = map[string]ContainerRates{
		"eks": {CPUCoreHour: 0.04048, MemoryGiBHour: 0.004445, Storage: map[string]float64{"gp3": 0.08, "io2": 0.125}},
		"gke": {CPUCoreHour: 0.0445, MemoryGiBHour: 0.0049225, Storage: map[string]float64{"standard-rwo": 0.10, "premium-rwo": 0.17}},
		"aks": {CPUCoreHour: 0.048, MemoryGiBHour: 0.006, Storage: map[string]float64{"managed-csi": 0.075, "managed-csi-premium": 0.15}},
		"k8s": {CPUCoreHour: 0.04, MemoryGiBHour: 0.005, Storage: map[string]float64{"standard": 0.08}},
	}
	return p
}

// Breakdown is the cost split of a resource or group.
type Breakdown struct {
	Compute float64 `json:"compute"`
	Storage float64 `json:"storage"`
	Total   float64 `json:"total"`
}

func (b *Breakdown) add(o Breakdown) {
	b.Compute += o.Compute
	b.Storage += o.Storage
	b.Total += o.Total
}
func (b Breakdown) scale(f float64) Breakdown {
	return Breakdown{round(b.Compute * f), round(b.Storage * f), round(b.Total * f)}
}

func round(v float64) float64 { return math.Round(v*10000) / 10000 }

// Hourly computes the hourly cost of a resource spec.
func (p *Pricing) Hourly(kind string, s model.ResourceSpec) (Breakdown, []string) {
	var b Breakdown
	var warn []string
	storage := func(items []model.Storage, prices map[string]float64) {
		for _, d := range items {
			price, ok := prices[d.Class]
			if !ok {
				warn = append(warn, fmt.Sprintf("no price for storage class %q", d.Class))
			}
			b.Storage += d.SizeGB * price / HoursPerMonth
		}
	}
	switch kind {
	case "vm":
		price, ok := p.VM.InstanceTypes[s.InstanceType]
		if !ok {
			warn = append(warn, fmt.Sprintf("no price for instance type %q", s.InstanceType))
		}
		b.Compute = price
		storage(s.Disks, p.VM.Disk)
	case "ose":
		r := float64(max(s.Replicas, 1))
		b.Compute = r * (s.CPU*p.OSE.CPUCoreHour + s.MemoryGiB*p.OSE.MemoryGiBHour)
		storage(s.PVCs, p.OSE.Storage)
	case "eks", "gke", "aks", "k8s":
		rates, ok := p.K8s[kind]
		if !ok {
			warn = append(warn, fmt.Sprintf("no k8s.%s rates in the pricing catalog", kind))
		}
		r := float64(max(s.Replicas, 1))
		b.Compute = r * (s.CPU*rates.CPUCoreHour + s.MemoryGiB*rates.MemoryGiBHour)
		storage(s.PVCs, rates.Storage)
	default:
		warn = append(warn, "kind must be vm, ose, eks, gke, aks or k8s")
	}
	b.Total = b.Compute + b.Storage
	return b, warn
}

// Service exposes cost tracking.
type Service struct {
	Store       store.Store
	DefaultFile string
	Now         func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// UpgradePricing validates a catalog's configVersion and converts n-1 to n:
// version 1 catalogs have no "k8s" section, so the defaults are filled in.
func UpgradePricing(p *Pricing) error {
	v, err := version.CheckConfig("pricing", p.ConfigVersion)
	if err != nil {
		return err
	}
	if v < 2 && p.K8s == nil {
		p.K8s = DefaultPricing().K8s
	}
	p.ConfigVersion = version.Config
	return nil
}

// Pricing loads the catalog: persisted config > pricing file > defaults.
func (s *Service) Pricing(ctx context.Context) *Pricing {
	if v, err := s.Store.GetConfig(ctx, "pricing"); err == nil {
		var p Pricing
		if json.Unmarshal([]byte(v), &p) == nil && UpgradePricing(&p) == nil {
			return &p
		}
	}
	if s.DefaultFile != "" {
		if b, err := os.ReadFile(s.DefaultFile); err == nil {
			var p Pricing
			if json.Unmarshal(b, &p) == nil {
				if err := UpgradePricing(&p); err != nil {
					slog.Warn("pricing file", "file", s.DefaultFile, "err", err)
					return DefaultPricing()
				}
				return &p
			}
			slog.Warn("bad pricing file", "file", s.DefaultFile)
		}
	}
	return DefaultPricing()
}

// ResourceCost is one resource with its costs.
type ResourceCost struct {
	*model.Resource
	Hourly   Breakdown `json:"hourly"`
	Monthly  Breakdown `json:"monthlyRunRate"`
	Window   Breakdown `json:"window"` // accumulated inside [from, to]
	Hours    float64   `json:"hoursInWindow"`
	Warnings []string  `json:"warnings,omitempty"`
}

// Summary is the cost report.
type Summary struct {
	Currency    string               `json:"currency"`
	From        time.Time            `json:"from"`
	To          time.Time            `json:"to"`
	Total       Breakdown            `json:"total"`
	RunRate     Breakdown            `json:"monthlyRunRate"`
	ByKind      map[string]Breakdown `json:"byKind"`
	BySite      map[string]Breakdown `json:"bySite"`
	ByComponent map[string]Breakdown `json:"byComponent"`
	Resources   []ResourceCost       `json:"resources"`
}

// Summarize computes accumulated and run-rate costs for [from, to].
func (s *Service) Summarize(ctx context.Context, from, to time.Time) (*Summary, error) {
	p := s.Pricing(ctx)
	rs, err := s.Store.ListResources(ctx, true)
	if err != nil {
		return nil, err
	}
	sum := &Summary{Currency: p.Currency, From: from, To: to, ByKind: map[string]Breakdown{},
		BySite: map[string]Breakdown{}, ByComponent: map[string]Breakdown{}, Resources: []ResourceCost{}}
	for _, r := range rs {
		h, warn := p.Hourly(r.Kind, r.Spec)
		start, end := r.StartedAt, to
		if r.StoppedAt != nil && r.StoppedAt.Before(end) {
			end = *r.StoppedAt
		}
		if start.Before(from) {
			start = from
		}
		hours := 0.0
		if end.After(start) {
			hours = end.Sub(start).Hours()
		}
		if hours == 0 && r.StoppedAt != nil {
			continue // not running in window
		}
		w := h.scale(hours)
		rc := ResourceCost{Resource: r, Hourly: h.scale(1), Window: w, Hours: round(hours), Warnings: warn}
		if r.StoppedAt == nil {
			rc.Monthly = h.scale(HoursPerMonth)
			sum.RunRate.add(rc.Monthly)
		}
		sum.Total.add(w)
		for m, k := range map[*map[string]Breakdown]string{&sum.ByKind: r.Kind, &sum.BySite: r.Site, &sum.ByComponent: r.Component} {
			b := (*m)[k]
			b.add(w)
			(*m)[k] = b
		}
		sum.Resources = append(sum.Resources, rc)
	}
	sum.Total, sum.RunRate = sum.Total.scale(1), sum.RunRate.scale(1)
	for _, m := range []map[string]Breakdown{sum.ByKind, sum.BySite, sum.ByComponent} {
		for k, v := range m {
			m[k] = v.scale(1)
		}
	}
	sort.Slice(sum.Resources, func(a, b int) bool { return sum.Resources[a].Window.Total > sum.Resources[b].Window.Total })
	return sum, nil
}

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// ExpireStale stops auto-registered resources not seen for 15 minutes
// (a pod or VM that went away without deregistering).
func (s *Service) ExpireStale(ctx context.Context) {
	rs, err := s.Store.ListResources(ctx, false)
	if err != nil {
		return
	}
	for _, r := range rs {
		var meta struct {
			Auto bool `json:"auto"`
		}
		_ = json.Unmarshal(r.Meta, &meta)
		if meta.Auto && s.now().Sub(r.LastSeen) > 15*time.Minute {
			_ = s.Store.StopResource(ctx, r.ID, r.LastSeen)
		}
	}
}

func init() {
	obs.Default.Describe("synmon_cost_hourly", "gauge", "Current hourly cost per component")
	obs.Default.Describe("synmon_cost_month_to_date", "gauge", "Accumulated cost since the start of the month")
	obs.Default.Describe("synmon_cost_monthly_run_rate", "gauge", "Projected monthly cost of running resources")
}

// Metrics registers Prometheus gauges for cost, refreshed at scrape time.
func (s *Service) Metrics() {
	obs.Default.OnScrape(func(r *obs.Registry) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		now := s.now()
		sum, err := s.Summarize(ctx, monthStart(now), now)
		if err != nil {
			return
		}
		r.ResetFamily("synmon_cost_hourly")
		for _, rc := range sum.Resources {
			if rc.StoppedAt == nil {
				r.Set("synmon_cost_hourly", map[string]string{"component": rc.Component, "kind": rc.Kind, "site": rc.Site, "resource": rc.ID, "currency": sum.Currency}, rc.Hourly.Total)
			}
		}
		r.Set("synmon_cost_month_to_date", map[string]string{"currency": sum.Currency}, sum.Total.Total)
		r.Set("synmon_cost_monthly_run_rate", map[string]string{"currency": sum.Currency}, sum.RunRate.Total)
	})
}

// Routes registers the cost API.
func (s *Service) Routes(mux *http.ServeMux, adminToken string) {
	a := func(f http.HandlerFunc) http.Handler { return auth.AppOwner(adminToken, f) }
	mux.Handle("GET /v1/cost/pricing", a(func(w http.ResponseWriter, r *http.Request) { obs.WriteJSON(w, 200, s.Pricing(r.Context())) }))
	mux.Handle("PUT /v1/cost/pricing", a(func(w http.ResponseWriter, r *http.Request) {
		var p Pricing
		if err := obs.ReadJSON(r, &p); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		if err := UpgradePricing(&p); err != nil {
			obs.Error(w, 422, err.Error())
			return
		}
		b, _ := json.Marshal(p)
		if err := s.Store.SetConfig(r.Context(), "pricing", string(b)); err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		obs.WriteJSON(w, 200, p)
	}))
	mux.Handle("GET /v1/cost/resources", a(func(w http.ResponseWriter, r *http.Request) {
		rs, err := s.Store.ListResources(r.Context(), r.URL.Query().Get("all") == "true")
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		if rs == nil {
			rs = []*model.Resource{}
		}
		obs.WriteJSON(w, 200, rs)
	}))
	mux.Handle("POST /v1/cost/resources", a(func(w http.ResponseWriter, r *http.Request) {
		var res model.Resource
		if err := obs.ReadJSON(r, &res); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		if res.ID == "" || res.Component == "" || !IsKind(res.Kind) {
			obs.Error(w, 400, "id, component and kind (vm|ose|eks|gke|aks|k8s) are required")
			return
		}
		if err := s.Store.UpsertResource(r.Context(), &res); err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		obs.WriteJSON(w, 200, res)
	}))
	mux.Handle("DELETE /v1/cost/resources/{id...}", a(func(w http.ResponseWriter, r *http.Request) {
		if err := s.Store.StopResource(r.Context(), r.PathValue("id"), s.now()); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				obs.Error(w, 404, "not found")
			} else {
				obs.Error(w, 500, err.Error())
			}
			return
		}
		w.WriteHeader(204)
	}))
	mux.Handle("POST /v1/cost/estimate", a(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Kind string             `json:"kind"`
			Spec model.ResourceSpec `json:"spec"`
		}
		if err := obs.ReadJSON(r, &req); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		p := s.Pricing(r.Context())
		h, warn := p.Hourly(req.Kind, req.Spec)
		obs.WriteJSON(w, 200, map[string]any{"currency": p.Currency, "hourly": h.scale(1), "monthly": h.scale(HoursPerMonth), "warnings": warn})
	}))
	mux.Handle("GET /v1/cost/summary", a(func(w http.ResponseWriter, r *http.Request) {
		now := s.now()
		from, to := monthStart(now), now
		if v := r.URL.Query().Get("from"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				obs.Error(w, 400, "from must be RFC3339")
				return
			}
			from = t
		}
		if v := r.URL.Query().Get("to"); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				obs.Error(w, 400, "to must be RFC3339")
				return
			}
			to = t
		}
		sum, err := s.Summarize(r.Context(), from, to)
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		obs.WriteJSON(w, 200, sum)
	}))
}

// SelfRegister keeps this process registered as a cost resource.
func SelfRegister(ctx context.Context, st store.Store, id, component, kind, site, specJSON string) {
	if specJSON == "" {
		return
	}
	var spec model.ResourceSpec
	if err := json.Unmarshal([]byte(specJSON), &spec); err != nil {
		slog.Warn("bad SYNMON_SELF_RESOURCE", "err", err)
		return
	}
	reg := func() {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		meta, _ := json.Marshal(map[string]any{"auto": true, "release": version.Release, "protocol": version.Protocol, "schema": version.Schema})
		_ = st.UpsertResource(c, &model.Resource{ID: id, Component: component, Kind: kind, Site: site, Spec: spec, Meta: meta})
	}
	reg()
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			reg()
		}
	}
}
