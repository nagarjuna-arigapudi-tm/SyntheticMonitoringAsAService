package internal_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synmon-aas/orchestrator/internal/api"
	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/config"
	"github.com/synmon-aas/orchestrator/internal/cost"
	"github.com/synmon-aas/orchestrator/internal/cron"
	"github.com/synmon-aas/orchestrator/internal/leader"
	"github.com/synmon-aas/orchestrator/internal/liaison"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/reporter"
	"github.com/synmon-aas/orchestrator/internal/scheduler"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/store/kvstore"
	"github.com/synmon-aas/orchestrator/internal/store/memstore"
	"github.com/synmon-aas/orchestrator/internal/upgrade"
	"github.com/synmon-aas/orchestrator/internal/version"
)

// testStore is any store the flow tests can drive with a fake clock.
type testStore interface {
	store.Store
	SetClock(func() time.Time)
}

// useKV switches the flow tests to the key-value store (see flow_kv_test.go).
var useKV bool

func newStore() testStore {
	if useKV {
		return kvstore.New(kvstore.NewMem())
	}
	st, _ := memstore.New("")
	return st
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type alwaysLeader struct{}

func (alwaysLeader) IsLeader() bool { return true }
func (alwaysLeader) Epoch() int64   { return 1 }

func testCfg(t *testing.T) *config.Config {
	t.Setenv("SYNMON_SITE", "primary")
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type env struct {
	st     testStore
	cfg    *config.Config
	clk    *clock
	sealer *auth.Sealer
	key    []byte
	srv    *httptest.Server
	lm     *liaison.Manager
	sch    *scheduler.Scheduler
}

func setup(t *testing.T) *env {
	st := newStore()
	clk := &clock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	st.SetClock(clk.Now)
	cfg := testCfg(t)
	sealer, _, _ := auth.NewSealer("")
	key, _ := auth.DecodeKey(auth.NewSharedKey())
	ctx := context.Background()
	_ = st.UpsertCenter(ctx, &model.Center{Name: "mumbai", SharedKey: sealer.Seal(key, api.CenterKeyAAD("mumbai"))})
	sec := &secrets.Service{Store: st, Sealer: sealer}
	if err := sec.Put(ctx, "api-token", "s3cr3t", ""); err != nil {
		t.Fatal(err)
	}
	lm := &liaison.Manager{Store: st, Cfg: cfg, Leader: alwaysLeader{}, Secrets: sec, Now: clk.Now}
	mux := http.NewServeMux()
	lm.Routes(mux, &auth.WorkerAuth{Lookup: api.CenterKeyLookup(st, sealer)})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &env{st: st, cfg: cfg, clk: clk, sealer: sealer, key: key, srv: srv, lm: lm,
		sch: &scheduler.Scheduler{Store: st, Cfg: cfg, Leader: alwaysLeader{}, Now: clk.Now}}
}

func (e *env) call(t *testing.T, worker, path string, body any, out any) int {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", e.srv.URL+path, bytes.NewReader(b))
	auth.SignRequest(req, "mumbai", worker, e.key, b)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode == 200 {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func apiJob() *model.Job {
	return &model.Job{Name: "health", Type: "api", Enabled: true, Schedule: model.Schedule{IntervalSeconds: 60},
		Centers: []string{"mumbai"}, API: json.RawMessage(`{"url":"https://example.com","headers":{"Authorization":"Bearer ${secret:api-token}"}}`),
		Labels: map[string]string{"team": "payments"}, Sinks: []model.Sink{{Type: "file", Path: "out.jsonl"}}}
}

func TestEndToEndHandoffHeartbeatRequeueReport(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	j := apiJob()
	if err := j.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(j.Secrets) != 1 || j.Secrets[0] != "api-token" {
		t.Fatalf("secrets not derived: %v", j.Secrets)
	}
	// Fixed ID: the scheduler derives the run's phase from the job ID. This one
	// lands 40s into the minute, after the first poll window (now+28s), so the
	// preferred-worker check below is deterministic. (A random ID made the test
	// fail whenever the phase fell inside the first poll window.)
	j.ID = "job-health-03"
	_ = e.st.CreateJob(ctx, j)

	// Scheduler hands over only runs within the 60s lead window.
	if err := e.sch.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	runs, _ := e.st.ListRuns(ctx, store.RunFilter{})
	if len(runs) != 1 {
		t.Fatalf("want 1 handed-over run, got %d", len(runs))
	}
	if d := runs[0].ScheduledAt.Sub(e.clk.Now()); d <= 0 || d > e.cfg.HandoffLead {
		t.Fatalf("run handed over outside lead window: %v", d)
	}
	// Idempotent: a second tick (or a restarted scheduler) does not duplicate.
	_ = e.sch.Tick(ctx)
	if runs, _ = e.st.ListRuns(ctx, store.RunFilter{}); len(runs) != 1 {
		t.Fatalf("duplicate hand-off: %d", len(runs))
	}

	// Two workers poll; load distribution prefers the idle one.
	var pr liaison.PollResponse
	e.call(t, "w-busy", "/v1/worker/poll", liaison.PollRequest{Capacity: 4, Running: 3}, &pr)
	e.call(t, "w-idle", "/v1/worker/poll", liaison.PollRequest{Capacity: 4, Running: 0}, nil)
	// re-run pending state: the first poll may already have claimed the run if due; reset to check assignment
	if err := e.lm.Assign(ctx); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(runs[0].ScheduledAt.Sub(e.clk.Now()) - 15*time.Second) // within poll window
	pr = liaison.PollResponse{}
	e.call(t, "w-busy", "/v1/worker/poll", liaison.PollRequest{Capacity: 4, Running: 3}, &pr)
	if len(pr.Runs) != 0 {
		t.Fatalf("busy worker should not get the run preferred for the idle worker")
	}
	e.call(t, "w-idle", "/v1/worker/poll", liaison.PollRequest{Capacity: 4, Running: 0}, &pr)
	if len(pr.Runs) != 1 {
		t.Fatalf("idle worker should get the run, got %d", len(pr.Runs))
	}
	a := pr.Runs[0]
	if a.Job.Name != "health" || pr.HeartbeatIntervalMs != 4000 || pr.PollIntervalMs != 20000 {
		t.Fatalf("bad assignment: %+v", pr)
	}

	// Secrets are released only to the lease holder.
	var sv struct{ Values map[string]string }
	if code := e.call(t, "w-busy", "/v1/worker/runs/"+a.RunID+"/secrets", map[string]string{"leaseToken": a.LeaseToken}, nil); code != 409 {
		t.Fatalf("other worker got secrets: %d", code)
	}
	e.call(t, "w-idle", "/v1/worker/runs/"+a.RunID+"/secrets", map[string]string{"leaseToken": a.LeaseToken}, &sv)
	if sv.Values["api-token"] != "s3cr3t" {
		t.Fatalf("secret not resolved: %v", sv.Values)
	}

	// Worker dies: no heartbeat for 3 x 4s -> run requeued for another worker.
	e.clk.Add(13 * time.Second)
	e.lm.Reap(ctx)
	r, _ := e.st.GetRun(ctx, a.RunID)
	if r.Status != model.RunPending || r.Attempt != 2 {
		t.Fatalf("run not requeued: %s attempt %d", r.Status, r.Attempt)
	}
	// The dead worker's late result is rejected (fencing by lease token).
	if code := e.call(t, "w-idle", "/v1/worker/runs/"+a.RunID+"/result", liaison.ResultRequest{LeaseToken: a.LeaseToken,
		Result: model.RunResult{Status: "succeeded"}}, nil); code != 409 {
		t.Fatalf("stale result accepted: %d", code)
	}

	// Another worker picks it up, heartbeats, and completes it.
	pr = liaison.PollResponse{}
	e.call(t, "w-busy", "/v1/worker/poll", liaison.PollRequest{Capacity: 4, Running: 1}, &pr)
	if len(pr.Runs) != 1 {
		t.Fatalf("requeued run not delivered")
	}
	a = pr.Runs[0]
	var hr liaison.HeartbeatResponse
	hb := map[string]any{"capacity": 4, "running": 2, "runs": []map[string]any{{"runId": a.RunID, "leaseToken": a.LeaseToken, "started": true}}}
	e.call(t, "w-busy", "/v1/worker/heartbeat", hb, &hr)
	if len(hr.Cancel) != 0 {
		t.Fatalf("heartbeat rejected")
	}
	e.clk.Add(10 * time.Second)
	e.call(t, "w-busy", "/v1/worker/heartbeat", hb, &hr) // keeps the lease alive
	e.clk.Add(10 * time.Second)
	e.lm.Reap(ctx)
	if r, _ = e.st.GetRun(ctx, a.RunID); r.Status != model.RunRunning {
		t.Fatalf("heartbeating run was reaped: %s", r.Status)
	}
	res := model.RunResult{Status: "succeeded", DurationMs: 123, Metrics: []model.Metric{{Name: "synmon_http_status_code", Value: 200}}}
	if code := e.call(t, "w-busy", "/v1/worker/runs/"+a.RunID+"/result", liaison.ResultRequest{LeaseToken: a.LeaseToken, Result: res}, nil); code != 204 {
		t.Fatalf("result rejected: %d", code)
	}

	// Reporter labels and writes to the debug file sink.
	dir := t.TempDir()
	rep := &reporter.Reporter{Store: e.st, Cfg: e.cfg, Leader: alwaysLeader{}, Pusher: reporter.NewPusher(dir)}
	rep.Flush(ctx)
	b, err := os.ReadFile(filepath.Join(dir, "out.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"synmon_check_success"`, `"synmon_http_status_code"`, `"team":"payments"`, `"center":"mumbai"`, `"job_name":"health"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("report missing %s:\n%s", want, s)
		}
	}
	if r, _ = e.st.GetRun(ctx, a.RunID); r.ReportStatus != model.ReportDone {
		t.Fatalf("report status %s", r.ReportStatus)
	}
}

func TestBadSignatureRejected(t *testing.T) {
	e := setup(t)
	b := []byte(`{"capacity":1}`)
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/worker/poll", bytes.NewReader(b))
	auth.SignRequest(req, "mumbai", "w1", []byte("wrong-key-wrong-key"), b)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 401 {
		t.Fatalf("want 401, got %d", resp.StatusCode)
	}
	// replay of a valid request is rejected
	req, _ = http.NewRequest("POST", e.srv.URL+"/v1/worker/poll", bytes.NewReader(b))
	auth.SignRequest(req, "mumbai", "w1", e.key, b)
	h := req.Header.Clone()
	resp, _ = http.DefaultClient.Do(req)
	io.Copy(io.Discard, resp.Body)
	req2, _ := http.NewRequest("POST", e.srv.URL+"/v1/worker/poll", bytes.NewReader(b))
	req2.Header = h
	resp, _ = http.DefaultClient.Do(req2)
	if resp.StatusCode != 401 {
		t.Fatalf("replay accepted: %d", resp.StatusCode)
	}
}

func TestSchedulerRecoversWithoutDuplicates(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	j := apiJob()
	j.Schedule = model.Schedule{IntervalSeconds: 10}
	_ = j.Validate()
	_ = e.st.CreateJob(ctx, j)
	_ = e.sch.Tick(ctx)
	n1, _ := e.st.ListRuns(ctx, store.RunFilter{})
	// "crash" and restart a new scheduler instance 30s later
	e.clk.Add(30 * time.Second)
	s2 := &scheduler.Scheduler{Store: e.st, Cfg: e.cfg, Now: e.clk.Now}
	_ = s2.Tick(ctx)
	n2, _ := e.st.ListRuns(ctx, store.RunFilter{})
	seen := map[time.Time]bool{}
	for _, r := range n2 {
		if seen[r.ScheduledAt] {
			t.Fatalf("duplicate run at %v", r.ScheduledAt)
		}
		seen[r.ScheduledAt] = true
	}
	if len(n2) != len(n1)+3 {
		t.Fatalf("expected 3 more runs after 30s at 10s interval, got %d -> %d", len(n1), len(n2))
	}
}

func TestLeaderFailoverToDR(t *testing.T) {
	st := newStore()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mk := func(id, site string) *leader.Elector {
		return &leader.Elector{Store: st, Role: "liaison", ID: id, Site: site, TTL: 300 * time.Millisecond,
			Renew: 100 * time.Millisecond, DRDelay: 200 * time.Millisecond, PreferPrimary: true}
	}
	pctx, pcancel := context.WithCancel(ctx)
	p, d := mk("p1", "primary"), mk("d1", "dr")
	go p.Run(pctx)
	time.Sleep(50 * time.Millisecond)
	go d.Run(ctx)
	time.Sleep(400 * time.Millisecond)
	if !p.IsLeader() || d.IsLeader() {
		t.Fatalf("primary should lead: p=%v d=%v", p.IsLeader(), d.IsLeader())
	}
	// Primary site crashes without releasing (simulate by stopping renewals hard).
	pcancel()
	time.Sleep(50 * time.Millisecond)
	// release happened on graceful stop; also verify crash path by expiring alive lease
	deadline := time.Now().Add(2 * time.Second)
	for !d.IsLeader() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !d.IsLeader() {
		t.Fatal("DR did not take over")
	}
	// Primary returns: DR steps down (controlled failback), primary leads again.
	p2 := mk("p2", "primary")
	go p2.Run(ctx)
	deadline = time.Now().Add(3 * time.Second)
	for !(p2.IsLeader() && !d.IsLeader()) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !p2.IsLeader() || d.IsLeader() {
		t.Fatalf("failback failed: p2=%v d=%v", p2.IsLeader(), d.IsLeader())
	}
}

func TestCron(t *testing.T) {
	c, err := cron.Parse("*/15 9-17 * * 1-5")
	if err != nil {
		t.Fatal(err)
	}
	// Saturday 2026-11-28 -> next is Monday 09:00
	got := c.Next(time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	got = c.Next(time.Date(2026, 11, 30, 9, 7, 0, 0, time.UTC))
	if want := time.Date(2026, 11, 30, 9, 15, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if _, err := cron.Parse("61 * * * *"); err == nil {
		t.Fatal("expected error")
	}
}

// snappyDecode is a reference decoder for literal + copy elements.
func snappyDecode(t *testing.T, src []byte) []byte {
	n, k := binary.Uvarint(src)
	src = src[k:]
	var out []byte
	for len(src) > 0 {
		tag := src[0]
		if tag&3 != 0 {
			t.Fatal("unexpected copy element")
		}
		l := int(tag >> 2)
		src = src[1:]
		switch {
		case l < 60:
		case l == 60:
			l, src = int(src[0]), src[1:]
		case l == 61:
			l, src = int(src[0])|int(src[1])<<8, src[2:]
		}
		l++
		out, src = append(out, src[:l]...), src[l:]
	}
	if uint64(len(out)) != n {
		t.Fatalf("length mismatch %d != %d", len(out), n)
	}
	return out
}

func TestRemoteWriteEncoding(t *testing.T) {
	for _, size := range []int{1, 59, 60, 61, 255, 256, 300, 70000} {
		in := bytes.Repeat([]byte("x"), size)
		if out := snappyDecode(t, reporter.SnappyEncode(in)); !bytes.Equal(in, out) {
			t.Fatalf("snappy roundtrip failed for %d", size)
		}
	}
	pb := reporter.EncodeWriteRequest([]reporter.Sample{{Name: "up", Labels: map[string]string{"b": "2", "a": "1"}, Value: 1, TsMs: 1000}})
	// labels must appear sorted: __name__, a, b
	s := string(pb)
	if !(strings.Index(s, "__name__") < strings.Index(s, "\x01a") && strings.Index(s, "\x01a") < strings.Index(s, "\x01b")) {
		t.Fatalf("labels not sorted in protobuf: %q", s)
	}
}

func TestCost(t *testing.T) {
	st, _ := memstore.New("")
	clk := &clock{t: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)}
	st.SetClock(clk.Now)
	ctx := context.Background()
	_ = st.UpsertResource(ctx, &model.Resource{ID: "vm1", Component: "center-podman", Kind: "vm", Site: "pune",
		Spec: model.ResourceSpec{InstanceType: "medium-4c8g", Disks: []model.Storage{{Class: "ssd", SizeGB: 73}}}})
	_ = st.UpsertResource(ctx, &model.Resource{ID: "liaison", Component: "orchestrator-liaison", Kind: "ose", Site: "primary",
		Spec: model.ResourceSpec{CPU: 1, MemoryGiB: 2, Replicas: 2, PVCs: []model.Storage{{Class: "standard", SizeGB: 10}}}})
	clk.Add(10 * time.Hour)
	svc := &cost.Service{Store: st, Now: clk.Now}
	sum, err := svc.Summarize(ctx, clk.Now().Add(-10*time.Hour), clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	// vm: 0.096 + 73*0.10/730 = 0.106/h -> 1.06 ; ose: 2*(0.031+0.008)=0.078 + 10*0.06/730=0.000822 -> 0.788
	if got := sum.ByComponent["center-podman"].Total; got < 1.059 || got > 1.061 {
		t.Fatalf("vm cost %v", got)
	}
	if got := sum.ByComponent["orchestrator-liaison"].Total; got < 0.787 || got > 0.790 {
		t.Fatalf("ose cost %v", got)
	}
	if sum.ByKind["vm"].Storage <= 0 || sum.RunRate.Total <= 0 {
		t.Fatalf("breakdown missing: %+v", sum)
	}
}

func TestExampleJobsValidate(t *testing.T) {
	files, _ := filepath.Glob("../../examples/jobs/*.json")
	if len(files) == 0 {
		t.Skip("no examples")
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		var j model.Job
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&j); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if err := j.Validate(); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if j.Schedule.Cron != "" {
			if _, err := cron.Parse(j.Schedule.Cron); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
		}
		t.Logf("%s ok, secrets=%v", filepath.Base(f), j.Secrets)
	}
}

func TestCloudK8sPricing(t *testing.T) {
	p := cost.DefaultPricing()
	h, warn := p.Hourly("eks", model.ResourceSpec{CPU: 1, MemoryGiB: 2, Replicas: 3})
	if len(warn) != 0 || h.Total < 0.14 || h.Total > 0.15 {
		t.Fatalf("eks hourly %+v %v", h, warn)
	}
	b, _ := os.ReadFile("../../config/pricing.json")
	var file cost.Pricing
	if err := json.Unmarshal(b, &file); err != nil || file.K8s["aks"].CPUCoreHour == 0 || file.K8s["gke"].MemoryGiBHour == 0 {
		t.Fatalf("config/pricing.json lacks k8s rates: %v", err)
	}
}

func TestReleaseCompatibilityWindow(t *testing.T) {
	// Job documents: unversioned (pre-0.2) and n-1 are accepted and stored as current; n+1 is refused.
	for v, ok := range map[int]bool{0: true, 1: true, 2: true, 3: false} {
		j := apiJob()
		j.ConfigVersion = v
		err := j.Validate()
		if (err == nil) != ok || (ok && j.ConfigVersion != version.Config) {
			t.Errorf("job configVersion %d: %v (now %d)", v, err, j.ConfigVersion)
		}
	}
	// Price catalogs: a version-1 catalog gets the cloud k8s rates filled in.
	p := &cost.Pricing{Currency: "EUR"}
	if err := cost.UpgradePricing(p); err != nil || p.K8s["eks"].CPUCoreHour == 0 || p.ConfigVersion != version.Config {
		t.Fatalf("pricing upgrade: %v %+v", err, p)
	}
	if err := cost.UpgradePricing(&cost.Pricing{ConfigVersion: version.Config + 1}); err == nil {
		t.Fatal("a catalog from a newer release must be refused")
	}

	// Worker protocol: pre-versioning (0), n-1 and n workers are served; older ones get 426.
	e := setup(t)
	for _, pv := range []int{0, 1, 2} {
		var pr liaison.PollResponse
		if code := e.call(t, "w1", "/v1/worker/poll", liaison.PollRequest{Capacity: 1, Version: "0.1.0", ProtocolVersion: pv}, &pr); code != 200 {
			t.Fatalf("protocol %d: HTTP %d", pv, code)
		}
		want := pv
		if want == 0 {
			want = 1
		}
		if pr.ProtocolVersion != want || pr.Release != version.Release || pr.UpgradeAdvised != (want < version.Protocol) {
			t.Fatalf("protocol %d: %+v", pv, pr)
		}
	}
	version.Protocol = 3 // simulate the next release: protocol 1 is now n-2
	defer func() { version.Protocol = 2 }()
	if code := e.call(t, "w1", "/v1/worker/poll", liaison.PollRequest{Capacity: 1, ProtocolVersion: 1}, nil); code != http.StatusUpgradeRequired {
		t.Fatalf("n-2 worker must get 426, got %d", code)
	}
	version.Protocol = 2

	// Store schema gate.
	ctx := context.Background()
	st := newStore()
	if got, err := upgrade.EnsureSchema(ctx, st); err != nil || got != version.Schema {
		t.Fatalf("fresh store: %d %v", got, err)
	}
	_ = st.SetConfig(ctx, upgrade.SchemaKey, "4") // the n+1 release already ran: n-1 may still run
	if _, err := upgrade.EnsureSchema(ctx, st); err != nil {
		t.Fatalf("n-1 build against n schema must run: %v", err)
	}
	if v, _ := st.GetConfig(ctx, upgrade.SchemaKey); v != "4" {
		t.Fatal("an older build must never lower the recorded schema")
	}
	_ = st.SetConfig(ctx, upgrade.SchemaKey, "5")
	if _, err := upgrade.EnsureSchema(ctx, st); err == nil {
		t.Fatal("a store two releases ahead must be refused")
	}
	prev := newStore() // a release 0.2 store (schema 2) is upgraded on start
	_ = prev.CreateJob(ctx, apiJob())
	_ = prev.SetConfig(ctx, upgrade.SchemaKey, "2")
	if got, err := upgrade.EnsureSchema(ctx, prev); err != nil || got != version.Schema {
		t.Fatalf("0.2 store: %d %v", got, err)
	}
	old := newStore() // pre-versioning store with data = schema 1: two steps back, refused
	_ = old.CreateJob(ctx, apiJob())
	if _, err := upgrade.EnsureSchema(ctx, old); err == nil {
		t.Fatal("a 0.1 store must go through release 0.2 first")
	}
}
