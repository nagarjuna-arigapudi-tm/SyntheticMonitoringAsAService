// Package tenancy adds tenants (ORGs), business units (BUs) and roles to the
// management API.
//
// Roles:
//
//	App owner    runs the platform: tenants, monitoring centers, cloud deploy,
//	             cost, releases; may change any job, BU or secret, but never
//	             reads a secret value.
//	Client admin one ORG: every job, report and secret of the ORG, registers
//	             BUs, marks reports public.
//	BU edit      one BU of one ORG: creates, changes and deletes its jobs, sees
//	             its reports, sets or replaces its secrets (cannot read values).
//	BU view      one BU of one ORG: reads job configuration, reports and secret
//	             values.
//
// The ORG of a user comes from a claim in the SSO token (settings.OrgClaim,
// default "org"); the roles inside the ORG come from group membership, with
// group names configured by the App owner (defaults
// synthetic_monitoring_client_admin, synthetic_monitoring_{bu}_edit,
// synthetic_monitoring_{bu}_view; {org} may be used as well). A user whose ORG
// is not registered, or whose groups match nothing, gets no access.
//
// The registry lives in the store's app_config: tenancy.settings,
// tenancy.orgs (ORG name -> claim value) and tenancy.org.<name> (one document
// per ORG with its BUs), so changes in one ORG never rewrite another's.
package tenancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/store"
)

// invalidError is a request the caller must fix (HTTP 422).
type invalidError struct{ msg string }

func (e invalidError) Error() string { return e.msg }

func invalid(format string, a ...any) error { return invalidError{fmt.Sprintf(format, a...)} }

// Store keys.
const (
	keySettings = "tenancy.settings"
	keyOrgs     = "tenancy.orgs"
	keyOrg      = "tenancy.org."
)

// Settings are set by the App owner (PUT /v1/tenancy/settings). The App
// owner group and group claim come from the environment only, so nobody can
// lock the App owner out from the UI.
type Settings struct {
	OrgClaim         string `json:"orgClaim"`
	ClientAdminGroup string `json:"clientAdminGroup"`
	BUEditPattern    string `json:"buEditPattern"`
	BUViewPattern    string `json:"buViewPattern"`
	AppOwnerGroup    string `json:"appOwnerGroup,omitempty"` // read only (SYNMON_OIDC_ADMIN_GROUP)
	GroupClaim       string `json:"groupClaim,omitempty"`    // read only (SYNMON_OIDC_GROUP_CLAIM)
}

// DefaultSettings are used until the App owner saves settings.
func DefaultSettings() Settings {
	return Settings{OrgClaim: "org", ClientAdminGroup: "synthetic_monitoring_client_admin",
		BUEditPattern: "synthetic_monitoring_{bu}_edit", BUViewPattern: "synthetic_monitoring_{bu}_view"}
}

// Validate checks the group patterns.
func (s Settings) Validate() error {
	var errs []string
	if strings.TrimSpace(s.OrgClaim) == "" {
		errs = append(errs, "orgClaim is required")
	}
	if strings.TrimSpace(s.ClientAdminGroup) == "" || strings.Contains(s.ClientAdminGroup, "{bu}") {
		errs = append(errs, "clientAdminGroup is required and cannot contain {bu}")
	}
	for n, p := range map[string]string{"buEditPattern": s.BUEditPattern, "buViewPattern": s.BUViewPattern} {
		if strings.Count(p, "{bu}") != 1 {
			errs = append(errs, n+" must contain {bu} exactly once")
		}
	}
	if s.BUEditPattern == s.BUViewPattern {
		errs = append(errs, "buEditPattern and buViewPattern must differ")
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Group returns a group name for an ORG and BU from a pattern.
func Group(pattern, org, bu string) string {
	return strings.NewReplacer("{org}", org, "{bu}", bu).Replace(pattern)
}

// BU is a business unit of an ORG.
type BU struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	CreatedBy   string    `json:"createdBy,omitempty"`
	// Filled on read: the SSO groups that grant edit and view on this BU.
	EditGroup string `json:"editGroup,omitempty"`
	ViewGroup string `json:"viewGroup,omitempty"`
}

// Org is a tenant.
type Org struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	// ClaimValue is the value of the ORG claim in the users' tokens. Empty:
	// nobody signs in to this ORG (the default ORG starts that way).
	ClaimValue string `json:"claimValue"`
	// ClientAdminGroup overrides the setting for this ORG.
	ClientAdminGroup string `json:"clientAdminGroup,omitempty"`
	Disabled         bool   `json:"disabled,omitempty"`
	Deleted          bool   `json:"deleted,omitempty"` // tombstone (app_config has no delete)
	// SecretRefPrefixes lists the external secret references (vault:,
	// aws-sm:, gcp-sm:, azure-kv:, and the centers' local: and env:) jobs of
	// this ORG may use, as prefixes;
	// "*" allows any. Empty: only the ORG's own secrets. The orchestrator
	// reads external secrets with its own identity, so without this list one
	// tenant could read another's.
	SecretRefPrefixes []string `json:"secretRefPrefixes,omitempty"`
	// SinkURLPrefixes lists the metric sink URLs the ORG may push to; "*"
	// allows anything, file sinks included. Empty: any https URL that does
	// not resolve to a private, loopback or link-local address.
	SinkURLPrefixes []string  `json:"sinkUrlPrefixes,omitempty"`
	BUs             []BU      `json:"bus"`
	CreatedAt       time.Time `json:"createdAt"`
	// Filled on read.
	EffectiveClientAdminGroup string `json:"effectiveClientAdminGroup,omitempty"`
}

// HasBU reports whether the ORG has the BU.
func (o *Org) HasBU(bu string) bool {
	for _, b := range o.BUs {
		if b.Name == bu {
			return true
		}
	}
	return false
}

func defaultOrg() *Org {
	return &Org{Name: model.DefaultOrg, DisplayName: "Default", SecretRefPrefixes: []string{"*"}, SinkURLPrefixes: []string{"*"},
		BUs: []BU{{Name: model.DefaultBU, Description: "Jobs and secrets from before tenants existed"}}}
}

// Registry reads and writes settings and ORGs.
type Registry struct {
	Store         store.Store
	AppOwnerGroup string
	GroupClaim    string
	// Defaults replace DefaultSettings until the App owner saves settings
	// (SYNMON_TENANT_* environment variables); empty fields keep the built-in value.
	Defaults Settings

	mu sync.Mutex // serialises writes from this process
}

// Settings returns the effective settings.
func (r *Registry) Settings(ctx context.Context) (Settings, error) {
	s := DefaultSettings()
	d := r.Defaults
	s.OrgClaim = firstNonEmpty(d.OrgClaim, s.OrgClaim)
	s.ClientAdminGroup = firstNonEmpty(d.ClientAdminGroup, s.ClientAdminGroup)
	s.BUEditPattern = firstNonEmpty(d.BUEditPattern, s.BUEditPattern)
	s.BUViewPattern = firstNonEmpty(d.BUViewPattern, s.BUViewPattern)
	v, err := r.Store.GetConfig(ctx, keySettings)
	if err == nil {
		if err := json.Unmarshal([]byte(v), &s); err != nil {
			return s, fmt.Errorf("%s: %w", keySettings, err)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return s, err
	}
	s.AppOwnerGroup, s.GroupClaim = r.AppOwnerGroup, r.GroupClaim
	if s.GroupClaim == "" {
		s.GroupClaim = "groups"
	}
	return s, nil
}

// SaveSettings stores new settings.
func (r *Registry) SaveSettings(ctx context.Context, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	s.AppOwnerGroup, s.GroupClaim = "", ""
	b, _ := json.Marshal(s)
	return r.Store.SetConfig(ctx, keySettings, string(b))
}

func (r *Registry) index(ctx context.Context) (map[string]string, error) {
	idx := map[string]string{}
	v, err := r.Store.GetConfig(ctx, keyOrgs)
	if err == nil {
		if err := json.Unmarshal([]byte(v), &idx); err != nil {
			return nil, fmt.Errorf("%s: %w", keyOrgs, err)
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if _, ok := idx[model.DefaultOrg]; !ok {
		idx[model.DefaultOrg] = ""
	}
	return idx, nil
}

// Org returns one ORG (store.ErrNotFound if it does not exist).
func (r *Registry) Org(ctx context.Context, name string) (*Org, error) {
	v, err := r.Store.GetConfig(ctx, keyOrg+name)
	if errors.Is(err, store.ErrNotFound) && name == model.DefaultOrg {
		return defaultOrg(), nil
	}
	if err != nil {
		return nil, err
	}
	var o Org
	if err := json.Unmarshal([]byte(v), &o); err != nil {
		return nil, fmt.Errorf("%s%s: %w", keyOrg, name, err)
	}
	if o.Deleted {
		return nil, store.ErrNotFound
	}
	return &o, nil
}

// Orgs lists every ORG.
func (r *Registry) Orgs(ctx context.Context) ([]*Org, error) {
	idx, err := r.index(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*Org, 0, len(idx))
	for name := range idx {
		o, err := r.Org(ctx, name)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// OrgByClaim finds the ORG whose claim value matches.
func (r *Registry) OrgByClaim(ctx context.Context, claim string) (*Org, error) {
	if claim == "" {
		return nil, store.ErrNotFound
	}
	idx, err := r.index(ctx)
	if err != nil {
		return nil, err
	}
	for name, cv := range idx {
		if cv != "" && cv == claim {
			return r.Org(ctx, name)
		}
	}
	return nil, store.ErrNotFound
}

func (r *Registry) putOrg(ctx context.Context, o *Org) error {
	o.EffectiveClientAdminGroup = ""
	for i := range o.BUs {
		o.BUs[i].EditGroup, o.BUs[i].ViewGroup = "", ""
	}
	b, _ := json.Marshal(o)
	if err := r.Store.SetConfig(ctx, keyOrg+o.Name, string(b)); err != nil {
		return err
	}
	idx, err := r.index(ctx)
	if err != nil {
		return err
	}
	if cur, ok := idx[o.Name]; ok && cur == o.ClaimValue {
		return nil
	}
	idx[o.Name] = o.ClaimValue
	ib, _ := json.Marshal(idx)
	return r.Store.SetConfig(ctx, keyOrgs, string(ib))
}

// SaveOrg creates or updates an ORG's own fields; BUs are kept as stored.
func (r *Registry) SaveOrg(ctx context.Context, o *Org, create bool) (*Org, error) {
	if !model.ValidScopeName(o.Name) {
		return nil, invalid("ORG name must be lower case letters, digits and dashes (max 40)")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, err := r.Org(ctx, o.Name)
	switch {
	case err == nil && create && !(o.Name == model.DefaultOrg && isBuiltin(ctx, r)):
		return nil, store.ErrConflict
	case errors.Is(err, store.ErrNotFound) && !create:
		return nil, err
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	if o.ClaimValue != "" {
		if other, err := r.OrgByClaim(ctx, o.ClaimValue); err == nil && other.Name != o.Name {
			return nil, fmt.Errorf("%w: claim value %q already maps to ORG %s", store.ErrConflict, o.ClaimValue, other.Name)
		}
	}
	if cur != nil {
		o.BUs, o.CreatedAt = cur.BUs, cur.CreatedAt
	}
	if o.CreatedAt.IsZero() {
		o.CreatedAt = time.Now().UTC()
	}
	if o.BUs == nil {
		o.BUs = []BU{}
	}
	return o, r.putOrg(ctx, o)
}

func isBuiltin(ctx context.Context, r *Registry) bool {
	_, err := r.Store.GetConfig(ctx, keyOrg+model.DefaultOrg)
	return errors.Is(err, store.ErrNotFound)
}

// DeleteOrg removes an ORG that holds no jobs and no secrets.
func (r *Registry) DeleteOrg(ctx context.Context, name string) error {
	if name == model.DefaultOrg {
		return invalid("the default ORG cannot be deleted")
	}
	if err := r.inUse(ctx, name, ""); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.Org(ctx, name); err != nil {
		return err
	}
	idx, err := r.index(ctx)
	if err != nil {
		return err
	}
	delete(idx, name)
	ib, _ := json.Marshal(idx)
	if err := r.Store.SetConfig(ctx, keyOrgs, string(ib)); err != nil {
		return err
	}
	// app_config has no delete: leave a tombstone that Orgs() skips.
	return r.Store.SetConfig(ctx, keyOrg+name, `{"name":"`+name+`","disabled":true,"deleted":true,"bus":[]}`)
}

// AddBU registers a business unit.
func (r *Registry) AddBU(ctx context.Context, org string, bu BU) (*Org, error) {
	if !model.ValidScopeName(bu.Name) {
		return nil, invalid("BU name must be lower case letters, digits and dashes (max 40)")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	o, err := r.Org(ctx, org)
	if err != nil {
		return nil, err
	}
	if o.HasBU(bu.Name) {
		return nil, store.ErrConflict
	}
	bu.CreatedAt = time.Now().UTC()
	o.BUs = append(o.BUs, bu)
	sort.Slice(o.BUs, func(i, j int) bool { return o.BUs[i].Name < o.BUs[j].Name })
	return o, r.putOrg(ctx, o)
}

// DeleteBU removes a business unit that holds no jobs and no secrets.
func (r *Registry) DeleteBU(ctx context.Context, org, bu string) error {
	if err := r.inUse(ctx, org, bu); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	o, err := r.Org(ctx, org)
	if err != nil {
		return err
	}
	keep := o.BUs[:0]
	found := false
	for _, b := range o.BUs {
		if b.Name == bu {
			found = true
			continue
		}
		keep = append(keep, b)
	}
	if !found {
		return store.ErrNotFound
	}
	o.BUs = keep
	return r.putOrg(ctx, o)
}

// inUse refuses to remove an ORG (bu "") or BU that still has jobs or secrets.
func (r *Registry) inUse(ctx context.Context, org, bu string) error {
	jobs, err := r.Store.ListJobs(ctx)
	if err != nil {
		return err
	}
	n := 0
	for _, j := range jobs {
		j.NormaliseScope()
		if j.Org == org && (bu == "" || j.BU == bu) {
			n++
		}
	}
	secs, err := r.Store.ListSecrets(ctx)
	if err != nil {
		return err
	}
	m := 0
	for _, s := range secs {
		so, sb, _, ok := model.SplitSecretKey(s.Name)
		if !ok {
			so, sb = model.DefaultOrg, model.DefaultBU
		}
		if so == org && (bu == "" || sb == bu) {
			m++
		}
	}
	if n+m > 0 {
		return fmt.Errorf("%w: still holds %d jobs and %d secrets; delete or move them first", store.ErrConflict, n, m)
	}
	return nil
}

// Decorate fills the read-only group names of an ORG.
func (s Settings) Decorate(o *Org) *Org {
	c := *o
	c.EffectiveClientAdminGroup = Group(firstNonEmpty(o.ClientAdminGroup, s.ClientAdminGroup), o.Name, "")
	c.BUs = make([]BU, len(o.BUs))
	for i, b := range o.BUs {
		b.EditGroup, b.ViewGroup = Group(s.BUEditPattern, o.Name, b.Name), Group(s.BUViewPattern, o.Name, b.Name)
		c.BUs[i] = b
	}
	return &c
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// BURole is what a user may do in one BU.
type BURole struct {
	Edit bool `json:"edit"`
	View bool `json:"view"`
}

// Principal is a caller with its roles.
type Principal struct {
	Subject     string            `json:"subject"`
	AppOwner    bool              `json:"appOwner"`
	Dev         bool              `json:"dev,omitempty"`
	Org         string            `json:"org,omitempty"`
	OrgDisplay  string            `json:"orgDisplayName,omitempty"`
	ClientAdmin bool              `json:"clientAdmin"`
	BUs         map[string]BURole `json:"bus"`
	// Problem says why a signed-in user has no access, for the UI.
	Problem string `json:"problem,omitempty"`
}

func (p *Principal) inOrg(org string) bool { return p.Org != "" && p.Org == org }

// HasAccess reports whether the caller holds any role.
func (p *Principal) HasAccess() bool {
	return p.AppOwner || (p.Org != "" && (p.ClientAdmin || len(p.BUs) > 0))
}

// CanSee: read jobs and reports of the BU.
func (p *Principal) CanSee(org, bu string) bool {
	if p.AppOwner {
		return true
	}
	r := p.BUs[bu]
	return p.inOrg(org) && (p.ClientAdmin || r.Edit || r.View)
}

// CanEdit: create, change and delete jobs, set and delete secrets in the BU.
func (p *Principal) CanEdit(org, bu string) bool {
	if p.AppOwner {
		return true
	}
	return p.inOrg(org) && (p.ClientAdmin || p.BUs[bu].Edit)
}

// CanReadSecretValues: client admin of the ORG or BU view. Never the App owner.
func (p *Principal) CanReadSecretValues(org, bu string) bool {
	if p.AppOwner {
		return false
	}
	return p.inOrg(org) && (p.ClientAdmin || p.BUs[bu].View)
}

// CanAdmin: register BUs and publish reports in the ORG.
func (p *Principal) CanAdmin(org string) bool {
	return p.AppOwner || (p.inOrg(org) && p.ClientAdmin)
}

// EditableBUs lists the BUs of org the caller may edit (nil = all, for App
// owner and client admin).
func (p *Principal) EditableBUs(org string) []string {
	if p.AppOwner || (p.inOrg(org) && p.ClientAdmin) {
		return nil
	}
	var out []string
	if p.inOrg(org) {
		for b, r := range p.BUs {
			if r.Edit {
				out = append(out, b)
			}
		}
	}
	sort.Strings(out)
	return out
}

// Resolve works out the caller's roles from its identity.
func (r *Registry) Resolve(ctx context.Context) (*Principal, error) {
	id := auth.IdentityFrom(ctx)
	if id == nil {
		return nil, errors.New("not authenticated")
	}
	p := &Principal{Subject: id.Subject, AppOwner: id.AppOwner, Dev: id.Dev, BUs: map[string]BURole{}}
	if id.AppOwner {
		return p, nil
	}
	s, err := r.Settings(ctx)
	if err != nil {
		return nil, err
	}
	claim := id.ClaimString(s.OrgClaim)
	if claim == "" {
		p.Problem = fmt.Sprintf("your sign-in has no %q claim, so no ORG can be found; ask the App owner", s.OrgClaim)
		return p, nil
	}
	o, err := r.OrgByClaim(ctx, claim)
	if errors.Is(err, store.ErrNotFound) {
		p.Problem = fmt.Sprintf("ORG %q is not registered; ask the App owner to add it", claim)
		return p, nil
	}
	if err != nil {
		return nil, err
	}
	if o.Disabled {
		p.Problem = fmt.Sprintf("ORG %s is disabled", o.Name)
		return p, nil
	}
	groups := map[string]bool{}
	for _, g := range id.Groups {
		groups[g] = true
	}
	p.Org, p.OrgDisplay = o.Name, firstNonEmpty(o.DisplayName, o.Name)
	p.ClientAdmin = groups[Group(firstNonEmpty(o.ClientAdminGroup, s.ClientAdminGroup), o.Name, "")]
	for _, b := range o.BUs {
		role := BURole{Edit: groups[Group(s.BUEditPattern, o.Name, b.Name)], View: groups[Group(s.BUViewPattern, o.Name, b.Name)]}
		if role.Edit || role.View {
			p.BUs[b.Name] = role
		}
	}
	if !p.HasAccess() {
		p.Problem = fmt.Sprintf("you are in ORG %s but in none of its synthetic monitoring groups", o.Name)
	}
	return p, nil
}

// ---- job checks ----

// IsExternalRef reports whether a secret reference is resolved outside the
// orchestrator's own store.
func IsExternalRef(ref string) bool {
	for _, p := range []string{"vault:", "aws-sm:", "gcp-sm:", "azure-kv:"} {
		if strings.HasPrefix(ref, p) {
			return true
		}
	}
	return false
}

func allowed(prefixes []string, v string) bool {
	for _, p := range prefixes {
		if p == "*" || (p != "" && strings.HasPrefix(v, p)) {
			return true
		}
	}
	return false
}

// AllowsSecretRef reports whether a job of the ORG may use the reference.
func (o *Org) AllowsSecretRef(ref string) bool {
	return !IsExternalRef(ref) || allowed(o.SecretRefPrefixes, ref)
}

// AnySink reports whether the ORG may push anywhere (file sinks, private
// networks): the default ORG, or one the App owner opened with "*".
func (o *Org) AnySink() bool { return allowed(o.SinkURLPrefixes, "") }

// SinkSecretRefs returns the secret references of a job's sinks.
func SinkSecretRefs(j *model.Job) []string {
	var out []string
	for _, s := range j.Sinks {
		if s.Auth == nil {
			continue
		}
		for _, n := range []string{s.Auth.UsernameSecret, s.Auth.PasswordSecret, s.Auth.TokenSecret} {
			if n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// CheckJob enforces the ORG's limits on a job: its BU exists, external secret
// references are allowed, sinks go where the ORG may push.
func (o *Org) CheckJob(j *model.Job) error {
	var errs []string
	if !o.HasBU(j.BU) {
		errs = append(errs, fmt.Sprintf("BU %q is not registered in ORG %s", j.BU, o.Name))
	}
	for _, ref := range append(append([]string{}, j.Secrets...), SinkSecretRefs(j)...) {
		if !o.AllowsSecretRef(ref) {
			errs = append(errs, fmt.Sprintf("secret reference %q is not allowed for ORG %s (ask the App owner to allow its prefix)", ref, o.Name))
		}
	}
	// local: and env: are resolved by the shared monitoring centers from
	// their own files and environment (which hold the center's key).
	for _, ref := range j.CenterRefs() {
		if !allowed(o.SecretRefPrefixes, ref) {
			errs = append(errs, fmt.Sprintf("reference %q reads the monitoring center's own secrets or environment and is not allowed for ORG %s", ref, o.Name))
		}
	}
	if !o.AnySink() {
		for i, s := range j.Sinks {
			if err := o.CheckSinkURL(s.Type, s.URL); err != nil {
				errs = append(errs, fmt.Sprintf("sinks[%d]: %v", i, err))
			}
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// CheckSinkURL checks a sink against the ORG's limits (static part; the
// reporter also checks the resolved address when it connects).
func (o *Org) CheckSinkURL(typ, raw string) error {
	if o.AnySink() {
		return nil
	}
	if typ == "file" {
		return errors.New("file sinks write to the orchestrator's disk and are not available to this ORG")
	}
	if len(o.SinkURLPrefixes) > 0 {
		if !allowed(o.SinkURLPrefixes, raw) {
			return fmt.Errorf("URL %q is not in the ORG's allowed sink prefixes", raw)
		}
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("URL %q must be https", raw)
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && PrivateIP(ip) {
		return fmt.Errorf("URL %q points to a private, loopback or link-local address", raw)
	}
	if h := strings.ToLower(u.Hostname()); h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".svc") || strings.Contains(h, ".svc.") || strings.HasSuffix(h, ".local") {
		return fmt.Errorf("URL %q points to an internal host name", raw)
	}
	return nil
}

// PrivateIP reports whether ip is loopback, private, link-local, CGNAT or
// otherwise not a public destination.
func PrivateIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 100 && v4[1]&0xc0 == 64 || v4[0] == 0 || v4[0] >= 240 // CGNAT, "this network", reserved
	}
	return false
}

// Audit logs a management action.
func Audit(ctx context.Context, action string, kv ...any) {
	args := append([]any{"principal", auth.Principal(ctx)}, kv...)
	slog.Info("audit: "+action, args...)
}
