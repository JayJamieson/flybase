// Package controlplane implements the HTTP API served alongside the ingress:
// the admin API under /api (platform token) and the user API under /public
// (per-user tokens), plus tenant provisioning, machine control, and hook sync.
package controlplane

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/jayjamieson/flybase/internal/assets"
	"github.com/jayjamieson/flybase/internal/auth"
	"github.com/jayjamieson/flybase/internal/config"
	"github.com/jayjamieson/flybase/internal/flyclient"
	"github.com/jayjamieson/flybase/internal/registry"
)

// Static web assets served at the platform root: a landing page plus the CLI
// install scripts. {{BASE_URL}} in the landing page is replaced per request.
var (
	//go:embed web/landing.html
	landingHTML string
	//go:embed web/install.sh
	installSh string
	//go:embed web/install.ps1
	installPs1 string
)

// Provisioner is the subset of flyclient the control plane depends on. It is
// an interface so the API can run (list/get) even when Fly credentials are
// absent, and so it is testable.
type Provisioner interface {
	CreateTenant(ctx context.Context, name, region, adminEmail, adminPW string) (flyclient.Provisioned, error)
	DeleteTenant(ctx context.Context, app string) error
	MachineState(ctx context.Context, app string) (string, error)
	StartTenant(ctx context.Context, app string) error
	StopTenant(ctx context.Context, app string) error
	RestartTenant(ctx context.Context, app string) error
	// TenantImage returns the image the tenant's Machine currently runs.
	TenantImage(ctx context.Context, app string) (string, error)
	// UpdateTenantImage swaps the tenant's Machine image in place (preserving
	// data + config) and returns the resulting Machine ID.
	UpdateTenantImage(ctx context.Context, app, image string) (string, error)
}

type Server struct {
	Reg  *registry.DB
	Prov Provisioner // may be nil if provisioning is not configured
	Cfg  *config.Config

	health *http.Client
	// checkHealth polls a tenant until it is healthy. It is a field so tests
	// can inject a stub in place of the Flycast /api/health poll.
	checkHealth func(ctx context.Context, app string) error
	// pushHooks writes a tenant's full hook set to its supervisor admin
	// listener over Flycast. A field so tests can stub the network call.
	pushHooks func(ctx context.Context, t registry.Tenant, hooks map[string]string) error
	// pushAssets writes a tenant's static frontend to its supervisor admin
	// listener over Flycast. A field so tests can stub the network call.
	pushAssets func(ctx context.Context, t registry.Tenant, p assets.Payload) error
	// fetchHooks reads the tenant-managed file set actually on the instance
	// (filename -> sha256) from its supervisor over Flycast, for drift checks.
	// A field so tests can stub the network call.
	fetchHooks func(ctx context.Context, t registry.Tenant) (map[string]string, error)

	// console holds admin-console session + template state, initialized by
	// ConsoleMux. Nil until the console listener is wired up.
	console *console
}

func New(reg *registry.DB, prov Provisioner, cfg *config.Config) *Server {
	s := &Server{
		Reg:  reg,
		Prov: prov,
		Cfg:  cfg,
		health: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
	s.checkHealth = s.waitHealthy
	s.pushHooks = s.pushHooksToTenant
	s.pushAssets = s.pushAssetsToTenant
	s.fetchHooks = s.fetchInstanceHooks
	return s
}

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,28}[a-z0-9])?$`)

// PublicMux returns the router for the control-plane API plus the ingress
// catch-all supplied by the caller. The /api/... admin endpoints are gated by
// the platform admin token; the ingress catch-all and /healthz are open.
func (s *Server) PublicMux(ingress http.Handler) http.Handler {
	mux := http.NewServeMux()
	admin := s.requireAdmin
	mux.HandleFunc("POST /api/tenants", admin(s.handleCreate))
	mux.HandleFunc("GET /api/tenants", admin(s.handleList))
	mux.HandleFunc("GET /api/tenants/{name}", admin(s.handleGet))
	mux.HandleFunc("GET /api/tenants/{name}/credentials", admin(s.handleCredentials))
	mux.HandleFunc("DELETE /api/tenants/{name}", admin(s.handleDelete))
	mux.HandleFunc("POST /api/tenants/{name}/start", admin(s.adminMachineAction("start")))
	mux.HandleFunc("POST /api/tenants/{name}/stop", admin(s.adminMachineAction("stop")))
	mux.HandleFunc("POST /api/tenants/{name}/restart", admin(s.adminMachineAction("restart")))
	mux.HandleFunc("GET /api/tenants/{name}/hooks", admin(s.hookHandler(s.resolveAdminTenant, s.handleHooksList)))
	mux.HandleFunc("PUT /api/tenants/{name}/hooks/{file...}", admin(s.hookHandler(s.resolveAdminTenant, s.handleHookPut)))
	mux.HandleFunc("DELETE /api/tenants/{name}/hooks/{file...}", admin(s.hookHandler(s.resolveAdminTenant, s.handleHookDelete)))
	mux.HandleFunc("POST /api/tenants/{name}/hooks/sync", admin(s.hookHandler(s.resolveAdminTenant, s.handleHooksSync)))
	mux.HandleFunc("PUT /api/tenants/{name}/assets", admin(s.hookHandler(s.resolveAdminTenant, s.handleAssetsPut)))
	mux.HandleFunc("GET /api/tenants/{name}/image", admin(s.hookHandler(s.resolveAdminTenant, s.handleImageStatus)))
	mux.HandleFunc("POST /api/tenants/{name}/upgrade", admin(s.hookHandler(s.resolveAdminTenant, s.handleUpgrade)))
	mux.HandleFunc("POST /api/tenants/{name}/disable", admin(s.adminSetDisabled(true)))
	mux.HandleFunc("POST /api/tenants/{name}/enable", admin(s.adminSetDisabled(false)))
	mux.HandleFunc("GET /api/users", admin(s.handleUsersList))
	mux.HandleFunc("GET /api/users/{email}/instances", admin(s.handleUserInstances))
	mux.HandleFunc("POST /api/users/{email}/disable", admin(s.handleUserDisable(true)))
	mux.HandleFunc("POST /api/users/{email}/enable", admin(s.handleUserDisable(false)))

	// Public plane (end users): register/login are open; the rest require a
	// user token and are scoped to the caller's own instances.
	user := s.requireUser
	mux.HandleFunc("POST /public/register", s.handleUserRegister)
	mux.HandleFunc("POST /public/login", s.handleUserLogin)
	mux.HandleFunc("POST /public/logout", user(s.handleUserLogout))
	mux.HandleFunc("POST /public/instances", user(s.handleUserCreateInstance))
	mux.HandleFunc("GET /public/instances", user(s.handleUserListInstances))
	mux.HandleFunc("GET /public/instances/{name}", user(s.handleUserGetInstance))
	mux.HandleFunc("DELETE /public/instances/{name}", user(s.handleUserDeleteInstance))
	mux.HandleFunc("POST /public/instances/{name}/start", user(s.userMachineAction("start")))
	mux.HandleFunc("POST /public/instances/{name}/stop", user(s.userMachineAction("stop")))
	mux.HandleFunc("POST /public/instances/{name}/restart", user(s.userMachineAction("restart")))
	mux.HandleFunc("GET /public/instances/{name}/hooks", user(s.hookHandler(s.ownedTenant, s.handleHooksList)))
	mux.HandleFunc("PUT /public/instances/{name}/hooks/{file...}", user(s.hookHandler(s.ownedTenant, s.handleHookPut)))
	mux.HandleFunc("DELETE /public/instances/{name}/hooks/{file...}", user(s.hookHandler(s.ownedTenant, s.handleHookDelete)))
	mux.HandleFunc("POST /public/instances/{name}/hooks/sync", user(s.hookHandler(s.ownedTenant, s.handleHooksSync)))
	mux.HandleFunc("PUT /public/instances/{name}/assets", user(s.hookHandler(s.ownedTenant, s.handleAssetsPut)))
	mux.HandleFunc("GET /public/instances/{name}/image", user(s.hookHandler(s.ownedTenant, s.handleImageStatus)))
	mux.HandleFunc("POST /public/instances/{name}/upgrade", user(s.hookHandler(s.ownedTenant, s.handleUpgrade)))

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// Platform landing page + CLI install scripts. The landing page is served
	// only for the platform's own root; on a tenant host in subdomain mode the
	// bare "/" is the tenant's own root, so we delegate to the ingress there.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if s.isPlatformRoot(r.Host) {
			s.handleLanding(w, r)
			return
		}
		ingress.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /install.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		_, _ = io.WriteString(w, installSh)
	})
	mux.HandleFunc("GET /install.ps1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, installPs1)
	})

	// Everything else is tenant traffic handled by the ingress.
	mux.Handle("/", ingress)
	return mux
}

// isPlatformRoot reports whether a bare "/" request on this host targets the
// platform itself (show the landing page) rather than a tenant. In path mode
// the root is always the platform; in subdomain mode a tenant lives at
// <name>.<BaseDomain>, so only the base domain (or the .fly.dev fallback) is
// the platform root.
func (s *Server) isPlatformRoot(host string) bool {
	if s.Cfg.RouterMode != config.RouterModeSubdomain {
		return true
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	if s.Cfg.BaseDomain != "" && host == s.Cfg.BaseDomain {
		return true
	}
	// The dedicated control-plane host (e.g. api-flybase.example.com) is a
	// sibling of BaseDomain, not covered by the *.BaseDomain wildcard, so it
	// must be recognized explicitly or the landing page 404s there.
	if s.Cfg.ControlPlaneHost != "" && host == s.Cfg.ControlPlaneHost {
		return true
	}
	return host == s.Cfg.SelfApp+".fly.dev"
}

// handleLanding serves the platform landing page, substituting the request's
// scheme+host so the install/quick-start commands reference this deployment.
func (s *Server) handleLanding(w http.ResponseWriter, r *http.Request) {
	base := "https://" + r.Host
	// {{TENANT_ADMIN_URL}} shows a tenant's dashboard URL in the current routing
	// style: https://myapp.<BaseDomain>/_/ in subdomain mode, or
	// https://<host>/myapp/_/ in path mode. Keeps the quick-start correct after
	// the subdomain cutover instead of hardcoding the path form.
	page := strings.ReplaceAll(landingHTML, "{{BASE_URL}}", base)
	page = strings.ReplaceAll(page, "{{TENANT_ADMIN_URL}}", s.tenantBaseURL(r, "myapp")+"/_/")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, page)
}

// requireAdmin wraps a handler so it is only reachable with the platform admin
// token. It FAILS CLOSED: if the token is unconfigured the admin API is
// disabled entirely, so a production deploy that forgets the secret is locked
// down rather than left open.
func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.PlatformAdminToken == "" {
			writeError(w, http.StatusServiceUnavailable, "admin API disabled: PLATFORM_ADMIN_TOKEN is not configured")
			return
		}
		tok := auth.BearerToken(r.Header.Get("Authorization"))
		if tok == "" || !auth.ConstantTimeEqual(tok, s.Cfg.PlatformAdminToken) {
			writeError(w, http.StatusUnauthorized, "unauthorized: platform admin token required")
			return
		}
		next(w, r)
	}
}

type ctxKey int

const userCtxKey ctxKey = iota

// requireUser authenticates a public-plane request via its bearer token and
// attaches the resolved user to the request context.
func (s *Server) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := auth.BearerToken(r.Header.Get("Authorization"))
		if tok == "" {
			writeError(w, http.StatusUnauthorized, "unauthorized: user token required")
			return
		}
		u, err := s.Reg.UserByTokenHash(r.Context(), auth.HashToken(tok))
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized: invalid token")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, u)))
	}
}

func userFrom(ctx context.Context) (registry.User, bool) {
	u, ok := ctx.Value(userCtxKey).(registry.User)
	return u, ok
}

type createRequest struct {
	Name       string `json:"name"`
	Region     string `json:"region"`
	OwnerEmail string `json:"owner_email"` // admin-only: assign an owning user
}

type tenantResponse struct {
	Name      string `json:"name"`
	App       string `json:"app"`
	MachineID string `json:"machine_id,omitempty"`
	Region    string `json:"region,omitempty"`
	Status    string `json:"status"`
	Disabled  bool   `json:"disabled"`
	AdminURL  string `json:"admin_url,omitempty"`
	APIURL    string `json:"api_url,omitempty"`
	AdminUser string `json:"admin_email,omitempty"`
	AdminPass string `json:"admin_password,omitempty"`
	LastError string `json:"last_error,omitempty"` // populated only when DEBUG is on
	CreatedAt string `json:"created_at,omitempty"`
}

// createSpec is the resolved provisioning input shared by the admin and public
// create paths.
type createSpec struct {
	name       string
	region     string
	adminEmail string // PB superuser email ("" -> generated admin@<name>.local)
	adminPW    string // PB superuser password ("" -> generated)
	owner      *int64 // owning user id (nil -> platform-owned)
}

// handleCreate is the admin create path. It optionally assigns an owning user
// (owner_email, which must already exist) and seeds the PB superuser with that
// user's email.
func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	spec := createSpec{name: req.Name, region: req.Region}
	if req.OwnerEmail != "" {
		u, err := s.Reg.GetUserByEmail(r.Context(), req.OwnerEmail)
		if err != nil {
			writeError(w, http.StatusBadRequest, "unknown owner_email (register the user first)")
			return
		}
		spec.owner = &u.ID
		spec.adminEmail = u.Email
	}
	s.doCreate(w, r, spec)
}

// doCreate validates, reserves the name, and provisions (sync with ?wait=true,
// else async). It always reveals the PB login in the response (shown once).
func (s *Server) doCreate(w http.ResponseWriter, r *http.Request, spec createSpec) {
	if !nameRe.MatchString(spec.name) {
		writeError(w, http.StatusBadRequest, "name must be DNS-safe: lowercase alphanumeric and hyphens, 1-30 chars")
		return
	}
	if s.Prov == nil {
		writeError(w, http.StatusServiceUnavailable, "provisioning not configured on this control plane")
		return
	}
	if spec.region == "" {
		spec.region = s.Cfg.DefaultRegion
	}

	// Reserve the name up front so concurrent creates collide here.
	if err := s.Reg.Create(r.Context(), registry.Tenant{
		Name:        spec.name,
		App:         config.AppPrefix + spec.name,
		Region:      spec.region,
		Status:      registry.StatusProvisioning,
		OwnerUserID: spec.owner,
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		if _, ok := s.Reg.ByName(spec.name); ok {
			writeError(w, http.StatusConflict, "tenant already exists")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to reserve tenant: "+err.Error())
		return
	}

	app := config.AppPrefix + spec.name
	if r.URL.Query().Get("wait") != "true" {
		// Provision in the background; the client polls GET .../{name}.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if err := s.provision(ctx, spec); err != nil {
				log.Printf("controlplane: async provision %s failed: %v", spec.name, err)
			}
		}()
		writeJSON(w, http.StatusAccepted, tenantResponse{
			Name: spec.name, App: app, Region: spec.region, Status: registry.StatusProvisioning,
		})
		return
	}

	if err := s.provision(r.Context(), spec); err != nil {
		writeError(w, http.StatusBadGateway, "provisioning failed: "+err.Error())
		return
	}
	final, err := s.Reg.Get(r.Context(), spec.name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := s.toResponse(r, final)
	resp.AdminUser = final.AdminEmail // credentials revealed once, on create
	resp.AdminPass = final.AdminPW
	writeJSON(w, http.StatusOK, resp)
}

// provision runs the flaps sequence, persists the results, and drives the
// tenant to healthy via a /api/health poll over Flycast.
func (s *Server) provision(ctx context.Context, spec createSpec) error {
	prov, err := s.Prov.CreateTenant(ctx, spec.name, spec.region, spec.adminEmail, spec.adminPW)
	if err != nil {
		_ = s.Reg.SetError(context.Background(), spec.name, err.Error())
		return err
	}
	if err := s.persistProvisioned(ctx, spec.name, prov); err != nil {
		return err
	}
	if err := s.checkHealth(ctx, prov.App); err != nil {
		wrapped := fmt.Errorf("tenant %s did not become healthy: %w", spec.name, err)
		_ = s.Reg.SetError(context.Background(), spec.name, wrapped.Error())
		return wrapped
	}
	return s.Reg.UpdateStatus(ctx, spec.name, registry.StatusHealthy, prov.MachineID)
}

func (s *Server) persistProvisioned(ctx context.Context, name string, p flyclient.Provisioned) error {
	return s.Reg.SetProvisioned(ctx, name, p.MachineID, p.FlycastIP, p.AdminEmail, p.AdminPW, p.AdminToken)
}

func (s *Server) waitHealthy(ctx context.Context, app string) error {
	url := fmt.Sprintf("http://%s.flycast:%d/api/health", app, config.TenantServicePort)
	deadline := time.Now().Add(2 * time.Minute)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := s.health.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("health status %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(2 * time.Second)
	}
	if lastErr == nil {
		lastErr = errors.New("timeout")
	}
	return lastErr
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	tenants, err := s.Reg.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]tenantResponse, 0, len(tenants))
	for _, t := range tenants {
		out = append(out, s.toResponse(r, t))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	t, err := s.Reg.Get(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tenant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.toResponse(r, t))
}

// handleCredentials returns the generated superuser email + password for a
// tenant. This is intentionally a separate endpoint (not part of get/list) so
// the secret is only exposed when explicitly requested. There is no auth in
// the PoC; add it before real use.
func (s *Server) handleCredentials(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	t, err := s.Reg.Get(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tenant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if t.AdminPW == "" {
		writeError(w, http.StatusServiceUnavailable, "credentials not yet available (tenant still provisioning)")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"name":           t.Name,
		"admin_email":    t.AdminEmail,
		"admin_password": t.AdminPW,
	})
}

// ---- hooks ----

const maxHookSize = 256 * 1024 // 256 KiB per hook file

// hookFileRe restricts hook filenames to safe *.pb.js names (no path
// separators, no traversal). The platform_ prefix is reserved for
// operator-baked hooks.
var hookFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.pb\.js$`)

// viewFileRe restricts tenant template files to a single-level views/*.html
// path (the layout $template.loadFiles resolves via ${__hooks}/views/...).
// No nested dirs, no traversal; the platform_ basename prefix stays reserved.
var viewFileRe = regexp.MustCompile(`^views/[A-Za-z0-9][A-Za-z0-9._-]*\.html$`)

type tenantResolver func(w http.ResponseWriter, r *http.Request) (registry.Tenant, bool)
type hookFunc func(w http.ResponseWriter, r *http.Request, t registry.Tenant)

// hookHandler wires a tenant resolver (admin: any; user: owned) to a hook
// operation.
func (s *Server) hookHandler(resolve tenantResolver, h hookFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := resolve(w, r)
		if !ok {
			return
		}
		h(w, r, t)
	}
}

func (s *Server) resolveAdminTenant(w http.ResponseWriter, r *http.Request) (registry.Tenant, bool) {
	t, err := s.Reg.Get(r.Context(), r.PathValue("name"))
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tenant not found")
		return registry.Tenant{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return registry.Tenant{}, false
	}
	return t, true
}

func (s *Server) handleHooksList(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	infos, err := s.Reg.ListHookInfo(r.Context(), t.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if infos == nil {
		infos = []registry.HookInfo{}
	}
	writeJSON(w, http.StatusOK, infos)
}

func (s *Server) handleHookPut(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	file := r.PathValue("file")
	if !validHookName(file) {
		writeError(w, http.StatusBadRequest, "invalid name: must be a *.pb.js hook or a views/*.html template, and not use the reserved platform_ prefix")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookSize+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	if len(body) > maxHookSize {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("hook exceeds %d bytes", maxHookSize))
		return
	}
	if err := s.Reg.PutHook(r.Context(), t.Name, file, string(body)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"filename": file, "status": "stored", "note": "run hooks/sync to apply"})
}

func (s *Server) handleHookDelete(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	file := r.PathValue("file")
	if err := s.Reg.DeleteHook(r.Context(), t.Name, file); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusNotFound, "hook not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"filename": file, "status": "deleted", "note": "run hooks/sync to apply"})
}

// handleHooksSync pushes the tenant's full stored hook set to its running
// supervisor (waking the Machine if needed) and reloads PocketBase via
// hooksWatch. ?restart=true forces a full Machine restart afterward.
func (s *Server) handleHooksSync(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	hooks, err := s.Reg.ListHooks(r.Context(), t.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.pushHooks(r.Context(), t, hooks); err != nil {
		writeError(w, http.StatusBadGateway, "hook sync failed: "+err.Error())
		return
	}
	_ = s.Reg.SetHookSynced(r.Context(), t.Name)
	restarted := false
	if r.URL.Query().Get("restart") == "true" && s.Prov != nil {
		if err := s.Prov.RestartTenant(r.Context(), t.App); err != nil {
			writeError(w, http.StatusBadGateway, "restart failed: "+err.Error())
			return
		}
		restarted = true
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": t.Name, "synced": len(hooks), "restarted": restarted})
}

// ---- image version / upgrade ----

// handleImageStatus reports the image the tenant is running versus the image
// the control plane currently ships (config.TenantImage). outdated is true when
// they differ, i.e. an upgrade is available. Reading the running image is a
// live Machines API call.
func (s *Server) handleImageStatus(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	if s.Prov == nil {
		writeError(w, http.StatusServiceUnavailable, "provisioning not configured")
		return
	}
	current, err := s.Prov.TenantImage(r.Context(), t.App)
	if err != nil {
		writeError(w, http.StatusBadGateway, "read tenant image: "+err.Error())
		return
	}
	target := s.Cfg.TenantImage
	writeJSON(w, http.StatusOK, map[string]any{
		"name":     t.Name,
		"current":  current,
		"target":   target,
		"outdated": target != "" && current != target,
	})
}

// handleUpgrade updates the tenant's Machine to the control plane's current
// image (config.TenantImage) in place, preserving data and config. It is a
// no-op (upgraded=false) when the tenant already runs the target image.
func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	if s.Prov == nil {
		writeError(w, http.StatusServiceUnavailable, "provisioning not configured")
		return
	}
	target := s.Cfg.TenantImage
	if target == "" {
		writeError(w, http.StatusServiceUnavailable, "TENANT_IMAGE not configured")
		return
	}
	current, err := s.Prov.TenantImage(r.Context(), t.App)
	if err != nil {
		writeError(w, http.StatusBadGateway, "read tenant image: "+err.Error())
		return
	}
	if current == target {
		writeJSON(w, http.StatusOK, map[string]any{
			"name": t.Name, "upgraded": false, "image": target, "note": "already up to date",
		})
		return
	}
	mid, err := s.Prov.UpdateTenantImage(r.Context(), t.App, target)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upgrade failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": t.Name, "upgraded": true, "from": current, "image": target, "machine_id": mid,
	})
}

// pushHooksToTenant PUTs the hook set to the supervisor admin listener over
// Flycast, authenticated with the tenant's preshared admin token.
func (s *Server) pushHooksToTenant(ctx context.Context, t registry.Tenant, hooks map[string]string) error {
	url := fmt.Sprintf("http://%s.flycast:%d/admin/hooks", t.App, config.TenantAdminPort)
	payload, _ := json.Marshal(map[string]any{"files": hooks})
	// A dedicated timeout: hitting the admin port may need to wake a stopped
	// Machine, which takes a few seconds.
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t.AdminToken)
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("supervisor returned %s", resp.Status)
	}
	return nil
}

// fetchInstanceHooks reads the tenant-managed file set actually present on the
// instance (filename -> sha256) from the supervisor's GET /admin/hooks over
// Flycast, authenticated with the tenant's preshared admin token. Reaching the
// admin port wakes a stopped Machine, so the timeout is generous. A 404 means
// the instance runs an older supervisor image without the read endpoint — the
// caller surfaces that as "upgrade the tenant to enable drift checks".
func (s *Server) fetchInstanceHooks(ctx context.Context, t registry.Tenant) (map[string]string, error) {
	url := fmt.Sprintf("http://%s.flycast:%d/admin/hooks", t.App, config.TenantAdminPort)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t.AdminToken)
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errUnsupported
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("supervisor returned %s", resp.Status)
	}
	var body struct {
		Files map[string]string `json:"files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&body); err != nil {
		return nil, err
	}
	if body.Files == nil {
		body.Files = map[string]string{}
	}
	return body.Files, nil
}

// errUnsupported signals the instance's supervisor predates a capability (here,
// the GET /admin/hooks drift-check endpoint), so the tenant must be upgraded.
var errUnsupported = errors.New("instance predates this capability; upgrade the tenant image")

// validHookName accepts either a root-level *.pb.js hook or a views/*.html
// template. The reserved platform_ prefix (checked on the basename) is rejected
// in both namespaces so tenant uploads can't clobber operator-baked files.
func validHookName(name string) bool {
	if !hookFileRe.MatchString(name) && !viewFileRe.MatchString(name) {
		return false
	}
	base := name
	if i := strings.LastIndex(name, "/"); i >= 0 {
		base = name[i+1:]
	}
	return !strings.HasPrefix(base, "platform_")
}

// ---- assets (static frontend) ----

// maxAssetsBody bounds the JSON deploy body. Content is base64 (about 4/3 of
// raw) plus key overhead, so allow double the decoded ceiling.
const maxAssetsBody = 2 * assets.MaxTotal

// handleAssetsPut receives a full frontend build and pushes it to the tenant's
// supervisor, which serves it from pb_public. Assets are not stored in the
// registry: the build is the source of truth, so re-provisioning means
// re-deploying.
func (s *Server) handleAssetsPut(w http.ResponseWriter, r *http.Request, t registry.Tenant) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAssetsBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	if len(body) > maxAssetsBody {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("deploy body exceeds %d bytes", maxAssetsBody))
		return
	}
	var p assets.Payload
	if err := json.Unmarshal(body, &p); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if err := p.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.pushAssets(r.Context(), t, p); err != nil {
		writeError(w, http.StatusBadGateway, "asset deploy failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": t.Name, "files": len(p.Files)})
}

// pushAssetsToTenant PUTs the frontend to the supervisor admin listener over
// Flycast, authenticated with the tenant's preshared admin token. Waking a
// stopped Machine can take a few seconds, so the timeout is generous.
func (s *Server) pushAssetsToTenant(ctx context.Context, t registry.Tenant, p assets.Payload) error {
	url := fmt.Sprintf("http://%s.flycast:%d/admin/assets", t.App, config.TenantAdminPort)
	payload, _ := json.Marshal(p)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+t.AdminToken)
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("supervisor returned %s", resp.Status)
	}
	return nil
}

// handleDelete removes a tenant. With ?force=true the registry row is removed
// even if the Fly-side teardown fails, recovering a half-provisioned tenant
// that has a DB record but no findable Machine or app.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	force := r.URL.Query().Get("force") == "true"
	t, err := s.Reg.Get(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tenant not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	flyErr := ""
	if s.Prov != nil {
		if err := s.Prov.DeleteTenant(r.Context(), t.App); err != nil {
			if !force {
				writeError(w, http.StatusBadGateway,
					"failed to destroy tenant app: "+err.Error()+" (retry with ?force=true to remove the record anyway)")
				return
			}
			flyErr = err.Error()
			log.Printf("controlplane: force-deleting %s despite Fly error: %v", name, err)
		}
	}
	if err := s.Reg.Delete(r.Context(), name); err != nil && !errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]string{"name": name, "status": "deleted"}
	if flyErr != "" {
		resp["forced"] = "true"
		if s.Cfg.Debug {
			resp["fly_error"] = flyErr
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// machineAction performs a start/stop/restart on a resolved tenant app.
func (s *Server) machineAction(w http.ResponseWriter, r *http.Request, t registry.Tenant, action string) {
	if s.Prov == nil {
		writeError(w, http.StatusServiceUnavailable, "provisioning not configured on this control plane")
		return
	}
	var err error
	switch action {
	case "start":
		err = s.Prov.StartTenant(r.Context(), t.App)
	case "stop":
		err = s.Prov.StopTenant(r.Context(), t.App)
	case "restart":
		err = s.Prov.RestartTenant(r.Context(), t.App)
	default:
		writeError(w, http.StatusInternalServerError, "unknown action")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, action+" failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": t.Name, "app": t.App, "action": action, "status": "ok"})
}

func (s *Server) adminMachineAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, err := s.Reg.Get(r.Context(), r.PathValue("name"))
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusNotFound, "tenant not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.machineAction(w, r, t, action)
	}
}

func (s *Server) userMachineAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := s.ownedTenant(w, r)
		if !ok {
			return
		}
		s.machineAction(w, r, t, action)
	}
}

// adminSetDisabled enables or disables a single tenant. A disabled tenant is
// refused at the ingress (403) and cannot be woken by browser traffic.
func (s *Server) adminSetDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := s.Reg.SetTenantDisabled(r.Context(), name, disabled); err != nil {
			if errors.Is(err, registry.ErrNotFound) {
				writeError(w, http.StatusNotFound, "tenant not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": name, "disabled": disabled})
	}
}

type userResponse struct {
	Email         string `json:"email"`
	InstanceLimit int    `json:"instance_limit"`
	Instances     int    `json:"instances"`
	Disabled      bool   `json:"disabled"`
	CreatedAt     string `json:"created_at"`
}

// handleUsersList returns every registered user with their instance count.
func (s *Server) handleUsersList(w http.ResponseWriter, r *http.Request) {
	users, err := s.Reg.ListUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]userResponse, 0, len(users))
	for _, u := range users {
		n, _ := s.Reg.CountByOwner(r.Context(), u.ID)
		out = append(out, userResponse{
			Email:         u.Email,
			InstanceLimit: u.InstanceLimit,
			Instances:     n,
			Disabled:      u.Disabled,
			CreatedAt:     u.CreatedAt.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUserInstances(w http.ResponseWriter, r *http.Request) {
	u, ok := s.userByPath(w, r)
	if !ok {
		return
	}
	tenants, err := s.Reg.ListByOwner(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]tenantResponse, 0, len(tenants))
	for _, t := range tenants {
		out = append(out, s.toResponse(r, t))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleUserDisable enables or disables a user and all of their instances.
func (s *Server) handleUserDisable(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := s.userByPath(w, r)
		if !ok {
			return
		}
		n, err := s.Reg.SetUserDisabled(r.Context(), u.ID, disabled)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"email": u.Email, "disabled": disabled, "instances_affected": n})
	}
}

// userByPath resolves the {email} path value to a user (404 if unknown).
func (s *Server) userByPath(w http.ResponseWriter, r *http.Request) (registry.User, bool) {
	email := strings.ToLower(r.PathValue("email"))
	u, err := s.Reg.GetUserByEmail(r.Context(), email)
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return registry.User{}, false
	}
	return u, true
}

// ---- public plane (users) ----

type credentialsRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type instanceRequest struct {
	Name     string `json:"name"`
	Password string `json:"password"` // PB superuser password ("" -> generated)
}

const minPasswordLen = 8

func (s *Server) handleUserRegister(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	email, ok := normalizeEmail(req.Email)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid email")
		return
	}
	if len(req.Password) < minPasswordLen {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("password must be at least %d characters", minPasswordLen))
		return
	}
	if _, err := s.Reg.GetUserByEmail(r.Context(), email); err == nil {
		writeError(w, http.StatusConflict, "email already registered")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to hash password")
		return
	}
	u, err := s.Reg.CreateUser(r.Context(), email, hash)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create user: "+err.Error())
		return
	}
	s.issueToken(w, u.ID, http.StatusCreated)
}

func (s *Server) handleUserLogin(w http.ResponseWriter, r *http.Request) {
	var req credentialsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	email, _ := normalizeEmail(req.Email)
	u, err := s.Reg.GetUserByEmail(r.Context(), email)
	if err != nil || !auth.CheckPassword(u.PasswordHash, req.Password) {
		// Same error whether the email is unknown or the password is wrong.
		writeError(w, http.StatusUnauthorized, "invalid email or password")
		return
	}
	s.issueToken(w, u.ID, http.StatusOK)
}

func (s *Server) issueToken(w http.ResponseWriter, userID int64, code int) {
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}
	if err := s.Reg.CreateToken(context.Background(), hash, userID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to store token")
		return
	}
	writeJSON(w, code, map[string]string{"token": raw})
}

func (s *Server) handleUserLogout(w http.ResponseWriter, r *http.Request) {
	tok := auth.BearerToken(r.Header.Get("Authorization"))
	if err := s.Reg.DeleteToken(r.Context(), auth.HashToken(tok)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleUserCreateInstance(w http.ResponseWriter, r *http.Request) {
	u, _ := userFrom(r.Context())
	if u.Disabled {
		writeError(w, http.StatusForbidden, "account disabled: contact the administrator")
		return
	}
	var req instanceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Password != "" && len(req.Password) < minPasswordLen {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("password must be at least %d characters", minPasswordLen))
		return
	}
	// Quota check.
	n, err := s.Reg.CountByOwner(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n >= u.InstanceLimit {
		writeError(w, http.StatusConflict, fmt.Sprintf("instance limit reached (%d/%d)", n, u.InstanceLimit))
		return
	}
	owner := u.ID
	s.doCreate(w, r, createSpec{
		name:       req.Name,
		adminEmail: u.Email, // PB superuser = the user's own login
		adminPW:    req.Password,
		owner:      &owner,
	})
}

func (s *Server) handleUserListInstances(w http.ResponseWriter, r *http.Request) {
	u, _ := userFrom(r.Context())
	tenants, err := s.Reg.ListByOwner(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]tenantResponse, 0, len(tenants))
	for _, t := range tenants {
		out = append(out, s.toResponse(r, t))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUserGetInstance(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ownedTenant(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.toResponse(r, t))
}

func (s *Server) handleUserDeleteInstance(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ownedTenant(w, r)
	if !ok {
		return
	}
	if s.Prov != nil {
		if err := s.Prov.DeleteTenant(r.Context(), t.App); err != nil {
			writeError(w, http.StatusBadGateway, "failed to destroy tenant app: "+err.Error())
			return
		}
	}
	if err := s.Reg.Delete(r.Context(), t.Name); err != nil && !errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": t.Name, "status": "deleted"})
}

// ownedTenant resolves the {name} path value and verifies the authenticated
// user owns it. A miss or an ownership mismatch both return 404 so users can't
// probe other tenants' names.
func (s *Server) ownedTenant(w http.ResponseWriter, r *http.Request) (registry.Tenant, bool) {
	u, ok := userFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return registry.Tenant{}, false
	}
	t, err := s.Reg.Get(r.Context(), r.PathValue("name"))
	if err != nil || t.OwnerUserID == nil || *t.OwnerUserID != u.ID {
		writeError(w, http.StatusNotFound, "instance not found")
		return registry.Tenant{}, false
	}
	return t, true
}

func normalizeEmail(raw string) (string, bool) {
	addr, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	return strings.ToLower(addr.Address), true
}

// toResponse builds the client-facing view, including tenant URLs derived from
// the current router mode and request host.
func (s *Server) toResponse(r *http.Request, t registry.Tenant) tenantResponse {
	resp := tenantResponse{
		Name:      t.Name,
		App:       t.App,
		MachineID: t.MachineID,
		Region:    t.Region,
		Status:    t.Status,
		Disabled:  t.Disabled,
		CreatedAt: t.CreatedAt.Format(time.RFC3339),
	}
	base := s.tenantBaseURL(r, t.Name)
	resp.AdminURL = base + "/_/"
	resp.APIURL = base + "/api/"
	// In debug mode, surface the last provisioning error so failures don't
	// require reading the Fly console logs.
	if s.Cfg.Debug {
		resp.LastError = t.LastError
	}
	return resp
}

func (s *Server) tenantBaseURL(r *http.Request, name string) string {
	if s.Cfg.RouterMode == config.RouterModeSubdomain {
		return fmt.Sprintf("https://%s.%s", name, s.Cfg.BaseDomain)
	}
	host := r.Host
	if host == "" {
		host = s.Cfg.SelfApp + ".fly.dev"
	}
	return fmt.Sprintf("https://%s/%s", host, name)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
