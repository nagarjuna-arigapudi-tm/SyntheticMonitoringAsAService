package tenancy

import (
	"errors"
	"net/http"
	"strings"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/store"
)

// Handler wraps a management endpoint: authenticates (auth.Bearer), works out
// the caller's roles and refuses callers without any role.
func (r *Registry) Handler(adminToken string, f func(http.ResponseWriter, *http.Request, *Principal)) http.Handler {
	return auth.Bearer(adminToken, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p, err := r.Resolve(req.Context())
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		if !p.HasAccess() {
			obs.Error(w, 403, "forbidden: "+p.Problem)
			return
		}
		f(w, req, p)
	}))
}

// Forbidden writes a 403.
func Forbidden(w http.ResponseWriter, what string) {
	obs.Error(w, 403, "forbidden: your role does not allow "+what)
}

// StoreErr maps store errors.
func StoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		obs.Error(w, 404, "not found")
	case errors.Is(err, store.ErrConflict):
		obs.Error(w, 409, strings.TrimPrefix(err.Error(), "conflict: "))
	case errors.As(err, new(invalidError)):
		obs.Error(w, 422, err.Error())
	default:
		obs.Error(w, 500, err.Error())
	}
}

// Routes registers who-am-I, settings, ORG and BU endpoints.
func (r *Registry) Routes(mux *http.ServeMux, adminToken string) {
	// GET /v1/me answers every signed-in user, also one without a role, so
	// the UI can explain what is missing.
	mux.Handle("GET /v1/me", auth.Bearer(adminToken, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p, err := r.Resolve(req.Context())
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		obs.WriteJSON(w, 200, p)
	})))
	mux.Handle("GET /v1/tenancy/settings", auth.AppOwner(adminToken, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s, err := r.Settings(req.Context())
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		obs.WriteJSON(w, 200, s)
	})))
	mux.Handle("PUT /v1/tenancy/settings", auth.AppOwner(adminToken, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var s Settings
		if err := obs.ReadJSON(req, &s); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		if err := r.SaveSettings(req.Context(), s); err != nil {
			obs.Error(w, 422, err.Error())
			return
		}
		Audit(req.Context(), "tenancy settings saved", "orgClaim", s.OrgClaim, "clientAdminGroup", s.ClientAdminGroup,
			"buEditPattern", s.BUEditPattern, "buViewPattern", s.BUViewPattern)
		out, _ := r.Settings(req.Context())
		obs.WriteJSON(w, 200, out)
	})))
	mux.Handle("GET /v1/orgs", r.Handler(adminToken, func(w http.ResponseWriter, req *http.Request, p *Principal) {
		s, err := r.Settings(req.Context())
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		var orgs []*Org
		if p.AppOwner {
			orgs, err = r.Orgs(req.Context())
		} else {
			var o *Org
			if o, err = r.Org(req.Context(), p.Org); err == nil {
				orgs = []*Org{o}
			}
		}
		if err != nil {
			StoreErr(w, err)
			return
		}
		out := make([]*Org, 0, len(orgs))
		for _, o := range orgs {
			d := s.Decorate(o)
			if !p.AppOwner { // tenants do not see the App owner's limits in detail
				d.ClaimValue, d.ClientAdminGroup = "", ""
			}
			out = append(out, d)
		}
		obs.WriteJSON(w, 200, out)
	}))
	saveOrg := func(create bool) http.Handler {
		return auth.AppOwner(adminToken, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var o Org
			if err := obs.ReadJSON(req, &o); err != nil {
				obs.Error(w, 400, err.Error())
				return
			}
			if !create {
				o.Name = req.PathValue("org")
			}
			saved, err := r.SaveOrg(req.Context(), &o, create)
			if err != nil {
				StoreErr(w, err)
				return
			}
			Audit(req.Context(), map[bool]string{true: "org created", false: "org updated"}[create], "org", o.Name,
				"claimValue", o.ClaimValue, "disabled", o.Disabled, "secretRefPrefixes", o.SecretRefPrefixes, "sinkUrlPrefixes", o.SinkURLPrefixes)
			s, _ := r.Settings(req.Context())
			obs.WriteJSON(w, map[bool]int{true: 201, false: 200}[create], s.Decorate(saved))
		}))
	}
	mux.Handle("POST /v1/orgs", saveOrg(true))
	mux.Handle("PUT /v1/orgs/{org}", saveOrg(false))
	mux.Handle("DELETE /v1/orgs/{org}", auth.AppOwner(adminToken, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := r.DeleteOrg(req.Context(), req.PathValue("org")); err != nil {
			StoreErr(w, err)
			return
		}
		Audit(req.Context(), "org deleted", "org", req.PathValue("org"))
		w.WriteHeader(204)
	})))
	mux.Handle("POST /v1/orgs/{org}/bus", r.Handler(adminToken, func(w http.ResponseWriter, req *http.Request, p *Principal) {
		org := req.PathValue("org")
		if !p.CanAdmin(org) {
			Forbidden(w, "registering BUs in ORG "+org)
			return
		}
		var b BU
		if err := obs.ReadJSON(req, &b); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		b.CreatedBy = p.Subject
		o, err := r.AddBU(req.Context(), org, b)
		if err != nil {
			StoreErr(w, err)
			return
		}
		Audit(req.Context(), "bu created", "org", org, "bu", b.Name)
		s, _ := r.Settings(req.Context())
		d := s.Decorate(o)
		for _, x := range d.BUs {
			if x.Name == b.Name {
				obs.WriteJSON(w, 201, x)
				return
			}
		}
	}))
	mux.Handle("DELETE /v1/orgs/{org}/bus/{bu}", r.Handler(adminToken, func(w http.ResponseWriter, req *http.Request, p *Principal) {
		org, bu := req.PathValue("org"), req.PathValue("bu")
		if !p.CanAdmin(org) {
			Forbidden(w, "removing BUs in ORG "+org)
			return
		}
		if err := r.DeleteBU(req.Context(), org, bu); err != nil {
			StoreErr(w, err)
			return
		}
		Audit(req.Context(), "bu deleted", "org", org, "bu", bu)
		w.WriteHeader(204)
	}))
}
