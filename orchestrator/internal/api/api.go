// Package api is the management API used by the UI and by automation:
// job definitions, monitoring centers, run history and the observability view.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/config"
	"github.com/synmon-aas/orchestrator/internal/cron"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/tenancy"
	"github.com/synmon-aas/orchestrator/internal/upgrade"
	"github.com/synmon-aas/orchestrator/internal/version"
)

// API is the management API service.
type API struct {
	Store   store.Store
	Cfg     *config.Config
	Sealer  *auth.Sealer
	Tenancy *tenancy.Registry
}

// CenterKeyAAD binds a sealed center key to its center.
func CenterKeyAAD(name string) string { return "center:" + name }

// CenterKeyLookup returns a KeyLookup for worker authentication.
func CenterKeyLookup(st store.Store, s *auth.Sealer) auth.KeyLookup {
	return func(ctx context.Context, center string) ([]byte, error) {
		c, err := st.GetCenter(ctx, center)
		if err != nil {
			return nil, err
		}
		return s.Open(c.SharedKey, CenterKeyAAD(center))
	}
}

func storeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		obs.Error(w, 404, "not found")
	case errors.Is(err, store.ErrConflict):
		msg := "conflict: name already used or version changed (reload and retry)"
		if e := err.Error(); e != store.ErrConflict.Error() {
			msg = e
		}
		obs.Error(w, 409, msg)
	default:
		obs.Error(w, 500, err.Error())
	}
}

// Routes registers the management API. Job and run endpoints are open to
// every role and filtered by ORG and BU; platform endpoints need App owner.
func (a *API) Routes(mux *http.ServeMux) {
	if a.Tenancy == nil {
		a.Tenancy = &tenancy.Registry{Store: a.Store, AppOwnerGroup: a.Cfg.OIDCAdminGroup, GroupClaim: a.Cfg.OIDCGroupClaim,
			Defaults: tenancy.Settings{OrgClaim: a.Cfg.TenantOrgClaim, ClientAdminGroup: a.Cfg.TenantClientAdminGroup,
				BUEditPattern: a.Cfg.TenantBUEditGroup, BUViewPattern: a.Cfg.TenantBUViewGroup}}
	}
	t := func(f func(http.ResponseWriter, *http.Request, *tenancy.Principal)) http.Handler {
		return a.Tenancy.Handler(a.Cfg.AdminToken, f)
	}
	owner := func(f http.HandlerFunc) http.Handler { return auth.AppOwner(a.Cfg.AdminToken, f) }
	mux.Handle("GET /v1/jobs", t(a.listJobs))
	mux.Handle("POST /v1/jobs", t(a.createJob))
	mux.Handle("POST /v1/jobs/validate", t(a.validateJob))
	mux.Handle("GET /v1/jobs/{id}", t(a.getJob))
	mux.Handle("PUT /v1/jobs/{id}", t(a.updateJob))
	mux.Handle("DELETE /v1/jobs/{id}", t(a.deleteJob))
	mux.Handle("PUT /v1/jobs/{id}/public", t(a.setPublic))
	mux.Handle("GET /v1/jobs/{id}/runs", t(a.jobRuns))
	mux.Handle("GET /v1/runs", t(a.listRuns))
	mux.Handle("GET /v1/runs/{id}", t(a.getRun))
	mux.Handle("GET /v1/centers", t(a.listCenters))
	mux.Handle("POST /v1/centers", owner(a.createCenter))
	mux.Handle("DELETE /v1/centers/{name}", owner(a.deleteCenter))
	mux.Handle("POST /v1/centers/{name}/rotate-key", owner(a.rotateKey))
	mux.Handle("GET /v1/workers", owner(a.listWorkers))
	mux.Handle("GET /v1/observability/overview", owner(a.overview))
	mux.Handle("GET /v1/versions", owner(a.versions))
	mux.Handle("GET /public/v1/reports/{pid}", http.HandlerFunc(a.publicReport))
	mux.Handle("GET /public/v1/auth-config", http.HandlerFunc(a.authConfig))
	a.Tenancy.Routes(mux, a.Cfg.AdminToken)
	if dir := os.Getenv("SYNMON_UI_DIR"); dir != "" {
		mux.Handle("GET /", spa(dir))
	}
}

// spa serves the built UI, falling back to index.html for client routes.
func spa(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := filepath.Join(dir, filepath.Clean("/"+r.URL.Path))
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			r.URL.Path = "/"
		}
		fs.ServeHTTP(w, r)
	})
}

func (a *API) listJobs(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	jobs, err := a.visibleJobs(r.Context(), p)
	if err != nil {
		storeErr(w, err)
		return
	}
	q := r.URL.Query()
	out := make([]*model.Job, 0, len(jobs))
	for _, j := range jobs {
		if (q.Get("org") == "" || q.Get("org") == j.Org) && (q.Get("bu") == "" || q.Get("bu") == j.BU) {
			out = append(out, j)
		}
	}
	obs.WriteJSON(w, 200, out)
}

// visibleJobs returns the jobs the caller may see, with ORG and BU filled.
func (a *API) visibleJobs(ctx context.Context, p *tenancy.Principal) ([]*model.Job, error) {
	jobs, err := a.Store.ListJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*model.Job, 0, len(jobs))
	for _, j := range jobs {
		j.NormaliseScope()
		if p.CanSee(j.Org, j.BU) {
			out = append(out, j)
		}
	}
	return out, nil
}

// resolveJob finds a job by id, by name inside the caller's ORG, or by
// "org/name". Jobs the caller may not see are reported as not found, so
// their existence does not leak across ORGs.
func (a *API) resolveJob(ctx context.Context, p *tenancy.Principal, ref string) (*model.Job, error) {
	jobs, err := a.visibleJobs(ctx, p)
	if err != nil {
		return nil, err
	}
	var byName []*model.Job
	for _, j := range jobs {
		switch {
		case j.ID == ref:
			return j, nil
		case j.ScopedName() == ref || j.Org+"/"+j.Name == ref:
			return j, nil
		case j.Name == ref && (p.AppOwner || j.Org == p.Org):
			byName = append(byName, j)
		}
	}
	switch len(byName) {
	case 0:
		return nil, store.ErrNotFound
	case 1:
		return byName[0], nil
	}
	return nil, fmt.Errorf("%w: several ORGs have a job named %q; use its id or org/name", store.ErrConflict, ref)
}

// authConfig tells the UI how to sign users in (no secrets: the UI is a
// public OIDC client using authorization code + PKCE).
func (a *API) authConfig(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"sso": a.Cfg.OIDCIssuer != "", "tokenLogin": a.Cfg.AdminToken != ""}
	if a.Cfg.OIDCIssuer != "" {
		out["issuer"], out["clientId"], out["scopes"] = a.Cfg.OIDCIssuer, a.Cfg.OIDCClientID, a.Cfg.OIDCScopes
	}
	obs.WriteJSON(w, 200, out)
}

func newPublicID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// decodeJob reads, scopes and checks a job for the caller. old is the stored
// job on update (nil on create).
func (a *API) decodeJob(w http.ResponseWriter, r *http.Request, p *tenancy.Principal, old *model.Job) (*model.Job, bool) {
	var j model.Job
	if err := obs.ReadJSON(r, &j); err != nil {
		obs.Error(w, 400, "invalid JSON: "+err.Error())
		return nil, false
	}
	// Scope: tenants always work in their own ORG.
	switch {
	case !p.AppOwner && j.Org != "" && j.Org != p.Org:
		tenancy.Forbidden(w, "jobs in ORG "+j.Org)
		return nil, false
	case !p.AppOwner:
		j.Org = p.Org
	case j.Org == "" && old != nil:
		j.Org = old.Org
	}
	if !p.AppOwner && !p.ClientAdmin && len(p.EditableBUs(p.Org)) == 0 {
		tenancy.Forbidden(w, "changing jobs (view only)")
		return nil, false
	}
	if j.BU == "" {
		if old != nil {
			j.BU = old.BU
		} else if bus := p.EditableBUs(p.Org); !p.AppOwner && len(bus) == 1 {
			j.BU = bus[0]
		} else if !p.AppOwner {
			obs.Error(w, 422, "bu is required: name the business unit the job belongs to")
			return nil, false
		}
	}
	if err := j.Validate(); err != nil {
		obs.Error(w, 422, err.Error())
		return nil, false
	}
	if old != nil && old.Org != j.Org && !p.AppOwner {
		tenancy.Forbidden(w, "moving a job to another ORG")
		return nil, false
	}
	if !p.CanEdit(j.Org, j.BU) {
		tenancy.Forbidden(w, fmt.Sprintf("changing jobs in BU %s of ORG %s", j.BU, j.Org))
		return nil, false
	}
	org, err := a.Tenancy.Org(r.Context(), j.Org)
	if err != nil {
		obs.Error(w, 422, "unknown ORG "+j.Org)
		return nil, false
	}
	if j.Org != model.DefaultOrg {
		if old := a.olderServices(r.Context()); len(old) > 0 {
			obs.Error(w, 409, "orchestrator services older than release "+version.Release+" are still running ("+strings.Join(old, ", ")+
				"); they would resolve this job's secrets outside its ORG. Finish the upgrade (Releases page) and try again")
			return nil, false
		}
	}
	if err := org.CheckJob(&j); err != nil {
		obs.Error(w, 422, err.Error())
		return nil, false
	}
	if j.Schedule.Cron != "" {
		if _, err := cron.Parse(j.Schedule.Cron); err != nil {
			obs.Error(w, 422, err.Error())
			return nil, false
		}
	}
	for _, c := range j.Centers {
		if _, err := a.Store.GetCenter(r.Context(), c); err != nil {
			obs.Error(w, 422, "unknown monitoring center "+c)
			return nil, false
		}
	}
	// Publishing is the client admin's (or App owner's) decision; others keep
	// whatever the job had. The public id is always made here, never taken
	// from the request.
	pub, pid := false, ""
	if old != nil && old.Org == j.Org {
		pub, pid = old.Public, old.PublicID
	}
	if p.CanAdmin(j.Org) {
		pub = j.Public
	}
	if !pub {
		pid = ""
	} else if pid == "" {
		pid = newPublicID()
	}
	j.Public, j.PublicID = pub, pid
	return &j, true
}

func (a *API) validateJob(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	if j, ok := a.decodeJob(w, r, p, nil); ok {
		obs.WriteJSON(w, 200, map[string]any{"valid": true, "secrets": j.Secrets, "org": j.Org, "bu": j.BU})
	}
}

func (a *API) createJob(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	j, ok := a.decodeJob(w, r, p, nil)
	if !ok {
		return
	}
	j.ID = ""
	if err := a.Store.CreateJob(r.Context(), j); err != nil {
		storeErr(w, err)
		return
	}
	tenancy.Audit(r.Context(), "job created", "job", j.ID, "name", j.Name, "org", j.Org, "bu", j.BU)
	obs.WriteJSON(w, 201, j)
}

func (a *API) getJob(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	j, err := a.resolveJob(r.Context(), p, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	obs.WriteJSON(w, 200, j)
}

func (a *API) updateJob(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	old, err := a.resolveJob(r.Context(), p, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	if !p.CanEdit(old.Org, old.BU) {
		tenancy.Forbidden(w, fmt.Sprintf("changing jobs in BU %s of ORG %s", old.BU, old.Org))
		return
	}
	j, ok := a.decodeJob(w, r, p, old)
	if !ok {
		return
	}
	j.ID = old.ID
	if err := a.Store.UpdateJob(r.Context(), j); err != nil {
		storeErr(w, err)
		return
	}
	tenancy.Audit(r.Context(), "job updated", "job", j.ID, "name", j.Name, "org", j.Org, "bu", j.BU, "version", j.Version)
	obs.WriteJSON(w, 200, j)
}

// setPublic publishes a job's report (or withdraws it): {"public": true}.
func (a *API) setPublic(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	j, err := a.resolveJob(r.Context(), p, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	if !p.CanAdmin(j.Org) {
		tenancy.Forbidden(w, "publishing reports of ORG "+j.Org)
		return
	}
	var body struct {
		Public bool `json:"public"`
	}
	if err := obs.ReadJSON(r, &body); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	j.Public = body.Public
	switch {
	case !j.Public:
		j.PublicID = ""
	case j.PublicID == "":
		j.PublicID = newPublicID()
	}
	j.Version = 0 // last writer wins for this flag
	if err := a.Store.UpdateJob(r.Context(), j); err != nil {
		storeErr(w, err)
		return
	}
	tenancy.Audit(r.Context(), "job report visibility", "job", j.ID, "org", j.Org, "public", j.Public)
	obs.WriteJSON(w, 200, map[string]any{"public": j.Public, "publicId": j.PublicID, "path": publicPath(j)})
}

func publicPath(j *model.Job) string {
	if !j.Public || j.PublicID == "" {
		return ""
	}
	return "/#/public/" + j.PublicID
}

func (a *API) deleteJob(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	j, err := a.resolveJob(r.Context(), p, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	if !p.CanEdit(j.Org, j.BU) {
		tenancy.Forbidden(w, fmt.Sprintf("deleting jobs in BU %s of ORG %s", j.BU, j.Org))
		return
	}
	if err := a.Store.DeleteJob(r.Context(), j.ID); err != nil {
		storeErr(w, err)
		return
	}
	tenancy.Audit(r.Context(), "job deleted", "job", j.ID, "name", j.Name, "org", j.Org, "bu", j.BU)
	w.WriteHeader(204)
}

func limit(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if n <= 0 || n > 1000 {
		n = 100
	}
	return n
}

func (a *API) jobRuns(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	j, err := a.resolveJob(r.Context(), p, r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	a.runs(w, r, store.RunFilter{JobID: j.ID, Center: r.URL.Query().Get("center"), Status: r.URL.Query().Get("status"), Limit: limit(r)})
}

func (a *API) listRuns(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	q := r.URL.Query()
	f := store.RunFilter{JobID: q.Get("job"), Center: q.Get("center"), Status: q.Get("status"), Limit: limit(r)}
	if f.JobID != "" {
		j, err := a.resolveJob(r.Context(), p, f.JobID)
		if err != nil {
			storeErr(w, err)
			return
		}
		f.JobID = j.ID
		a.runs(w, r, f)
		return
	}
	if p.AppOwner && q.Get("org") == "" && q.Get("bu") == "" {
		a.runs(w, r, f)
		return
	}
	// Tenants (or a filter by ORG/BU): the runs of the visible jobs, merged.
	jobs, err := a.visibleJobs(r.Context(), p)
	if err != nil {
		storeErr(w, err)
		return
	}
	var all []*model.Run
	for _, j := range jobs {
		if (q.Get("org") != "" && j.Org != q.Get("org")) || (q.Get("bu") != "" && j.BU != q.Get("bu")) {
			continue
		}
		jf := f
		jf.JobID = j.ID
		rs, err := a.Store.ListRuns(r.Context(), jf)
		if err != nil {
			storeErr(w, err)
			return
		}
		all = append(all, rs...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ScheduledAt.After(all[j].ScheduledAt) })
	if len(all) > f.Limit {
		all = all[:f.Limit]
	}
	if all == nil {
		all = []*model.Run{}
	}
	obs.WriteJSON(w, 200, all)
}

func (a *API) runs(w http.ResponseWriter, r *http.Request, f store.RunFilter) {
	runs, err := a.Store.ListRuns(r.Context(), f)
	if err != nil {
		storeErr(w, err)
		return
	}
	if runs == nil {
		runs = []*model.Run{}
	}
	obs.WriteJSON(w, 200, runs)
}

func (a *API) getRun(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	run, err := a.Store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		storeErr(w, err)
		return
	}
	if !p.AppOwner {
		j, err := a.Store.GetJob(r.Context(), run.JobID)
		if err != nil || func() bool { j.NormaliseScope(); return !p.CanSee(j.Org, j.BU) }() {
			storeErr(w, store.ErrNotFound)
			return
		}
	}
	obs.WriteJSON(w, 200, run)
}

// publicReport serves a published job's report without sign-in: name,
// description, centers and recent run outcomes and timings. No job
// configuration, labels, error texts, outputs or secrets.
func (a *API) publicReport(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	if len(pid) != 32 {
		obs.Error(w, 404, "not found")
		return
	}
	jobs, err := a.Store.ListJobs(r.Context())
	if err != nil {
		obs.Error(w, 500, "unavailable")
		return
	}
	var job *model.Job
	for _, j := range jobs {
		if j.Public && j.PublicID != "" && subtleEq(j.PublicID, pid) {
			job = j
			break
		}
	}
	if job == nil {
		obs.Error(w, 404, "not found")
		return
	}
	runs, err := a.Store.ListRuns(r.Context(), store.RunFilter{JobID: job.ID, Limit: 500})
	if err != nil {
		obs.Error(w, 500, "unavailable")
		return
	}
	type runView struct {
		Center      string     `json:"center"`
		ScheduledAt time.Time  `json:"scheduledAt"`
		FinishedAt  *time.Time `json:"finishedAt,omitempty"`
		Status      string     `json:"status"`
		DurationMs  float64    `json:"durationMs,omitempty"`
	}
	since := time.Now().Add(-24 * time.Hour)
	out := []runView{}
	ok, done := 0, 0
	for _, run := range runs {
		if run.ScheduledAt.Before(since) {
			continue
		}
		switch run.Status {
		case model.RunSucceeded, model.RunFailed, model.RunError, model.RunAbandoned:
		default:
			continue // not finished yet
		}
		var res struct {
			DurationMs float64 `json:"durationMs"`
		}
		_ = json.Unmarshal(run.Result, &res)
		out = append(out, runView{Center: run.Center, ScheduledAt: run.ScheduledAt, FinishedAt: run.FinishedAt, Status: run.Status, DurationMs: res.DurationMs})
		done++
		if run.Status == model.RunSucceeded {
			ok++
		}
	}
	var rate *float64
	if done > 0 {
		v := float64(ok) / float64(done)
		rate = &v
	}
	w.Header().Set("Cache-Control", "public, max-age=30")
	w.Header().Set("X-Robots-Tag", "noindex")
	obs.WriteJSON(w, 200, map[string]any{
		"name": job.Name, "description": job.Description, "type": job.Type, "centers": job.Centers,
		"enabled": job.Enabled, "successRate24h": rate, "runs": out, "generatedAt": time.Now().UTC(),
	})
}

func subtleEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := 0; i < len(a); i++ {
		v |= a[i] ^ b[i]
	}
	return v == 0
}

// listCenters is open to every role (jobs name centers); key fingerprints
// are for the App owner.
func (a *API) listCenters(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
	cs, err := a.Store.ListCenters(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	out := make([]centerResp, 0, len(cs))
	for _, c := range cs {
		cr := centerResp{Center: c}
		if p.AppOwner {
			cr.KeyFingerprint = c.KeyHash
		}
		out = append(out, cr)
	}
	obs.WriteJSON(w, 200, out)
}

type centerResp struct {
	*model.Center
	KeyFingerprint string `json:"keyFingerprint,omitempty"`
	SharedKey      string `json:"sharedKey,omitempty"` // returned only on create/rotate
	Note           string `json:"note,omitempty"`
}

func (a *API) createCenter(w http.ResponseWriter, r *http.Request) {
	var c model.Center
	if err := obs.ReadJSON(r, &c); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	if !model.ValidName(c.Name) {
		obs.Error(w, 422, "invalid center name")
		return
	}
	if _, err := a.Store.GetCenter(r.Context(), c.Name); err == nil {
		obs.Error(w, 409, "center exists; use rotate-key to issue a new key")
		return
	}
	a.issueKey(w, r, &c, 201)
}

func (a *API) issueKey(w http.ResponseWriter, r *http.Request, c *model.Center, code int) {
	key := auth.NewSharedKey()
	raw, _ := auth.DecodeKey(key)
	c.SharedKey = a.Sealer.Seal(raw, CenterKeyAAD(c.Name))
	c.KeyHash = auth.Fingerprint(raw)
	if err := a.Store.UpsertCenter(r.Context(), c); err != nil {
		storeErr(w, err)
		return
	}
	obs.WriteJSON(w, code, centerResp{Center: c, KeyFingerprint: c.KeyHash, SharedKey: key,
		Note: "Store sharedKey in the center's secret (SYNMON_SHARED_KEY). It is not shown again."})
}

func (a *API) rotateKey(w http.ResponseWriter, r *http.Request) {
	c, err := a.Store.GetCenter(r.Context(), r.PathValue("name"))
	if err != nil {
		storeErr(w, err)
		return
	}
	a.issueKey(w, r, c, 200)
}

func (a *API) deleteCenter(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	jobs, err := a.Store.ListJobs(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	var users []string
	for _, j := range jobs {
		for _, c := range j.Centers {
			if c == name {
				users = append(users, j.Name)
			}
		}
	}
	if len(users) > 0 {
		obs.Error(w, 409, "center is used by jobs: "+strings.Join(users, ", "))
		return
	}
	if err := a.Store.DeleteCenter(r.Context(), name); err != nil {
		storeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

type workerView struct {
	*model.Worker
	Alive bool    `json:"alive"`
	Load  float64 `json:"load"`
}

func (a *API) workers(ctx context.Context) ([]workerView, error) {
	ws, err := a.Store.ListWorkers(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make([]workerView, 0, len(ws))
	now := time.Now()
	for _, w := range ws {
		out = append(out, workerView{Worker: w, Alive: now.Sub(w.LastSeen) <= a.Cfg.WorkerDeadAfter, Load: w.Load()})
	}
	return out, nil
}

func (a *API) listWorkers(w http.ResponseWriter, r *http.Request) {
	ws, err := a.workers(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	obs.WriteJSON(w, 200, ws)
}

// overview powers the observability page.
func (a *API) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	now := time.Now().UTC()
	leases, err := a.Store.ListLeases(ctx)
	if err != nil {
		storeErr(w, err)
		return
	}
	type leaseView struct {
		*model.Lease
		Active bool `json:"active"`
	}
	var lv []leaseView
	site := ""
	for _, l := range leases {
		if strings.HasPrefix(l.Role, "alive-") {
			continue
		}
		active := l.ExpiresAt.After(now)
		lv = append(lv, leaseView{l, active})
		if l.Role == "liaison" && active {
			site = l.Site
		}
	}
	centers, err := a.Store.ListCenters(ctx)
	if err != nil {
		storeErr(w, err)
		return
	}
	ws, _ := a.workers(ctx)
	stats, _ := a.Store.RunStats(ctx, now.Add(-time.Hour))
	jobs, _ := a.Store.ListJobs(ctx)
	pending, _ := a.Store.ListRuns(ctx, store.RunFilter{Status: model.RunPending, Limit: 1000})
	reports, _ := a.Store.PendingReports(ctx, 1000)

	type centerView struct {
		*model.Center
		Workers      []workerView   `json:"workers"`
		AliveWorkers int            `json:"aliveWorkers"`
		Capacity     int            `json:"capacity"`
		Running      int            `json:"running"`
		Runs1h       map[string]int `json:"runsLastHour"`
		SuccessRate  *float64       `json:"successRate1h"`
		Jobs         int            `json:"jobs"`
		Pending      int            `json:"pendingRuns"`
	}
	cv := make([]centerView, 0, len(centers))
	for _, c := range centers {
		v := centerView{Center: c, Workers: []workerView{}, Runs1h: map[string]int{}}
		for _, wk := range ws {
			if wk.Center == c.Name {
				v.Workers = append(v.Workers, wk)
				if wk.Alive {
					v.AliveWorkers++
					v.Capacity += wk.Capacity
					v.Running += wk.Running
				}
			}
		}
		done, ok := 0, 0
		for _, s := range stats {
			if s.Center == c.Name {
				v.Runs1h[s.Status] += s.Count
				switch s.Status {
				case model.RunSucceeded:
					done += s.Count
					ok += s.Count
				case model.RunFailed, model.RunError, model.RunAbandoned:
					done += s.Count
				}
			}
		}
		if done > 0 {
			rate := float64(ok) / float64(done)
			v.SuccessRate = &rate
		}
		for _, j := range jobs {
			for _, jc := range j.Centers {
				if jc == c.Name {
					v.Jobs++
				}
			}
		}
		for _, p := range pending {
			if p.Center == c.Name {
				v.Pending++
			}
		}
		cv = append(cv, v)
	}
	enabled := 0
	for _, j := range jobs {
		if j.Enabled {
			enabled++
		}
	}
	obs.WriteJSON(w, 200, map[string]any{
		"time":          now,
		"activeSite":    site,
		"leases":        lv,
		"centers":       cv,
		"jobs":          map[string]int{"total": len(jobs), "enabled": enabled},
		"pendingRuns":   len(pending),
		"reportBacklog": len(reports),
		"settings": map[string]any{
			"handoffLeadSeconds":     a.Cfg.HandoffLead.Seconds(),
			"workerPollSeconds":      a.Cfg.WorkerPollInterval.Seconds(),
			"heartbeatSeconds":       a.Cfg.HeartbeatInterval.Seconds(),
			"heartbeatMissesAllowed": a.Cfg.HeartbeatMisses,
			"leaseTTLSeconds":        a.Cfg.LeaseTTL.Seconds(),
			"drTakeoverDelaySeconds": a.Cfg.DRTakeoverDelay.Seconds(),
		},
	})
}

// componentVersion is one running component and where its release stands.
type componentVersion struct {
	ID        string         `json:"id"`
	Component string         `json:"component"`
	Site      string         `json:"site,omitempty"`
	Release   string         `json:"release"`
	Protocol  int            `json:"protocol,omitempty"`
	Compat    version.Compat `json:"compat"`
	LastSeen  time.Time      `json:"lastSeen"`
}

// versions reports this build, the store schema and every component the
// orchestrator knows about (orchestrator services from their cost
// self-registration, workers from their polls), with their place in the
// current / n-1 window. Use it before and during rolling upgrades.
func (a *API) versions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var out []componentVersion
	if rs, err := a.Store.ListResources(ctx, false); err == nil {
		for _, res := range rs {
			if strings.HasPrefix(res.ID, "center:") {
				continue // workers are listed below
			}
			var m struct {
				Release  string `json:"release"`
				Protocol int    `json:"protocol"`
			}
			_ = json.Unmarshal(res.Meta, &m)
			if m.Release == "" && !strings.HasPrefix(res.Component, "orchestrator") {
				continue // a manually tracked resource, not a component
			}
			out = append(out, componentVersion{ID: res.ID, Component: res.Component, Site: res.Site, Release: m.Release,
				Protocol: m.Protocol, Compat: version.CompareRelease(m.Release), LastSeen: res.LastSeen})
		}
	}
	ws, _ := a.workers(ctx)
	for _, wk := range ws {
		if !wk.Alive {
			continue
		}
		out = append(out, componentVersion{ID: wk.Center + "/" + wk.ID, Component: "monitoring-center:" + wk.Center, Site: wk.Center,
			Release: wk.Version, Compat: version.CompareRelease(wk.Version), LastSeen: wk.LastSeen})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Component+out[i].ID < out[j].Component+out[j].ID })
	schema, _ := a.Store.GetConfig(ctx, upgrade.SchemaKey)
	counts := map[version.Compat]int{}
	var warnings []string
	for _, c := range out {
		counts[c.Compat]++
		switch c.Compat {
		case version.Unsupported:
			warnings = append(warnings, fmt.Sprintf("%s (%s) runs release %s, outside the supported window %s: upgrade or roll back now", c.ID, c.Component, c.Release, version.Current().Supports))
		case version.Unknown:
			warnings = append(warnings, fmt.Sprintf("%s (%s) reports no release (older than 0.2): treated as n-1, upgrade it", c.ID, c.Component))
		}
	}
	if out == nil {
		out = []componentVersion{}
	}
	obs.WriteJSON(w, 200, map[string]any{
		"this": version.Current(), "storeSchema": schema, "components": out, "counts": counts,
		"upgradeComplete": counts[version.Previous]+counts[version.Unknown]+counts[version.Unsupported] == 0,
		"warnings":        warnings,
	})
}

// olderServices lists orchestrator services seen in the last 10 minutes that
// run an older release. Those predate tenants: a 0.2 liaison or reporter
// resolves secrets without the job's ORG, so jobs of tenant ORGs wait until
// the orchestrator is upgraded.
func (a *API) olderServices(ctx context.Context) []string {
	rs, err := a.Store.ListResources(ctx, false)
	if err != nil {
		return nil
	}
	var out []string
	cut := time.Now().Add(-10 * time.Minute)
	for _, res := range rs {
		if !strings.HasPrefix(res.Component, "orchestrator") || res.LastSeen.Before(cut) {
			continue
		}
		var m struct {
			Release string `json:"release"`
		}
		_ = json.Unmarshal(res.Meta, &m)
		if c := version.CompareRelease(m.Release); c == version.Previous || c == version.Unknown || c == version.Unsupported {
			out = append(out, res.Component+"@"+firstNonEmpty(m.Release, "unknown"))
		}
	}
	sort.Strings(out)
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
