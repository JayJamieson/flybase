// Operator admin console: server-rendered management pages served on the
// private admin listener (config.AdminAddr). It is NOT exposed publicly — no
// [http_service] maps to that port — so it is reachable only over the org's
// 6PN, e.g. `fly proxy 8082:8082 -a pbplatform` then http://localhost:8082.
//
// Auth is a session cookie: the operator logs in once with PLATFORM_ADMIN_TOKEN
// (the same secret the JSON /api plane uses) and receives an opaque, in-memory
// session. Network isolation is the primary control; the login is
// defense-in-depth ("authless but unreachable is one misconfig from authless
// and reachable"). If PLATFORM_ADMIN_TOKEN is unset the console cannot be
// logged into (fail closed), matching the JSON admin plane.
package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jayjamieson/flybase/internal/auth"
	"github.com/jayjamieson/flybase/internal/config"
	"github.com/jayjamieson/flybase/internal/registry"
)

//go:embed console/*.html
var consoleFS embed.FS

const (
	consoleCookie = "flybase_console"
	sessionTTL    = 12 * time.Hour
)

// console holds the admin-console state: parsed templates and the in-memory
// session store. Sessions live in memory only, so a control-plane restart logs
// operators out — acceptable for a single-machine operator tool.
type console struct {
	tmpl     *template.Template
	mu       sync.Mutex
	sessions map[string]time.Time // session id -> expiry (UTC)
}

func newConsole() (*console, error) {
	t, err := template.ParseFS(consoleFS, "console/*.html")
	if err != nil {
		return nil, err
	}
	return &console{tmpl: t, sessions: map[string]time.Time{}}, nil
}

// newSession mints a session id and records its expiry.
func (c *console) newSession() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(b)
	c.mu.Lock()
	c.sessions[id] = time.Now().UTC().Add(sessionTTL)
	c.mu.Unlock()
	return id, nil
}

// valid reports whether a session id is live, and opportunistically evicts it
// if expired.
func (c *console) valid(id string) bool {
	if id == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	exp, ok := c.sessions[id]
	if !ok {
		return false
	}
	if time.Now().UTC().After(exp) {
		delete(c.sessions, id)
		return false
	}
	return true
}

func (c *console) drop(id string) {
	c.mu.Lock()
	delete(c.sessions, id)
	c.mu.Unlock()
}

// ConsoleMux returns the admin-console handler for the private admin listener.
// It returns nil (and logs) if templates fail to parse, letting the caller skip
// the listener rather than crash the whole ingress.
func (s *Server) ConsoleMux() http.Handler {
	c, err := newConsole()
	if err != nil {
		log.Printf("console: template parse failed, admin console disabled: %v", err)
		return nil
	}
	s.console = c

	mux := http.NewServeMux()
	guard := s.requireConsole

	mux.HandleFunc("GET /login", s.consoleLoginForm)
	mux.HandleFunc("POST /login", s.consoleLogin)
	mux.HandleFunc("POST /logout", s.consoleLogout)

	mux.HandleFunc("GET /{$}", guard(s.consoleTenants))
	mux.HandleFunc("POST /tenants", guard(s.consoleCreate))
	mux.HandleFunc("GET /tenants/{name}", guard(s.consoleTenantDetail))
	mux.HandleFunc("POST /tenants/{name}/start", guard(s.consoleMachineAction("start")))
	mux.HandleFunc("POST /tenants/{name}/stop", guard(s.consoleMachineAction("stop")))
	mux.HandleFunc("POST /tenants/{name}/restart", guard(s.consoleMachineAction("restart")))
	mux.HandleFunc("POST /tenants/{name}/enable", guard(s.consoleSetDisabled(false)))
	mux.HandleFunc("POST /tenants/{name}/disable", guard(s.consoleSetDisabled(true)))
	mux.HandleFunc("POST /tenants/{name}/upgrade", guard(s.consoleUpgrade))
	mux.HandleFunc("POST /tenants/{name}/delete", guard(s.consoleDelete))

	// Hooks + templates (pb_hooks/*.pb.js and views/*.html): view, edit, upload,
	// delete, and sync the registry-stored set to the instance.
	mux.HandleFunc("GET /tenants/{name}/hooks/new", guard(s.consoleHookEditor))
	mux.HandleFunc("GET /tenants/{name}/hooks/edit/{file...}", guard(s.consoleHookEditor))
	mux.HandleFunc("POST /tenants/{name}/hooks/save", guard(s.consoleHookSave))
	mux.HandleFunc("POST /tenants/{name}/hooks/delete/{file...}", guard(s.consoleHookDelete))
	mux.HandleFunc("POST /tenants/{name}/hooks/sync", guard(s.consoleHookSync))

	mux.HandleFunc("GET /users", guard(s.consoleUsers))
	mux.HandleFunc("POST /users/{email}/enable", guard(s.consoleUserDisabled(false)))
	mux.HandleFunc("POST /users/{email}/disable", guard(s.consoleUserDisabled(true)))

	return mux
}

// requireConsole gates a handler behind a valid session cookie, redirecting to
// /login otherwise.
func (s *Server) requireConsole(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ck, err := r.Cookie(consoleCookie)
		if err != nil || !s.console.valid(ck.Value) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

// ---- auth handlers ----

func (s *Server) consoleLoginForm(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie(consoleCookie); err == nil && s.console.valid(ck.Value) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderConsole(w, "login", pageData{Title: "Sign in", Err: r.URL.Query().Get("err")})
}

func (s *Server) consoleLogin(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.PlatformAdminToken == "" {
		s.renderConsole(w, "login", pageData{Title: "Sign in",
			Err: "console disabled: PLATFORM_ADMIN_TOKEN is not configured"})
		return
	}
	tok := r.FormValue("token")
	if tok == "" || !auth.ConstantTimeEqual(tok, s.Cfg.PlatformAdminToken) {
		s.renderConsole(w, "login", pageData{Title: "Sign in", Err: "invalid admin token"})
		return
	}
	id, err := s.console.newSession()
	if err != nil {
		s.renderConsole(w, "login", pageData{Title: "Sign in", Err: "failed to start session"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     consoleCookie,
		Value:    id,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		// Not Secure: the console is reached over http://localhost via
		// `fly proxy`, so a Secure cookie would never be sent back.
		MaxAge: int(sessionTTL / time.Second),
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) consoleLogout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie(consoleCookie); err == nil {
		s.console.drop(ck.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: consoleCookie, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- page data ----

type pageData struct {
	Title string
	Msg   string
	Err   string

	Tenants []tenantView
	Users   []userView
	Tenant  *tenantDetail
	Editor  *hookEditor
}

type tenantView struct {
	Name      string
	App       string
	Status    string
	Region    string
	Disabled  bool
	Owner     string
	CreatedAt string
}

type userView struct {
	Email     string
	Instances int
	Limit     int
	Disabled  bool
	CreatedAt string
}

type tenantDetail struct {
	tenantView
	MachineID     string
	AdminEmail    string
	AdminPassword string
	AdminURL      string
	LastError     string
	Hooks         []registry.HookInfo
	LastSync      string // formatted last hook-sync time ("" if never)
	Drift         *driftReport
	ImageCurrent  string
	ImageTarget   string
	ImageOutdated bool
	ImageErr      string
	ProvReady     bool
}

// hookEditor backs the create/edit page for a single hook or template file.
type hookEditor struct {
	TenantName string
	Filename   string
	Content    string
	IsNew      bool
}

// driftReport is the result of cross-checking the registry's stored hook set
// against what is actually on the instance.
type driftReport struct {
	Available bool             // instance answered the read endpoint
	Note      string           // why unavailable, or an upgrade hint
	Files     []hookFileStatus // per-file comparison (empty if unavailable)
	Drifted   bool             // any file differs / missing / extra
}

type hookFileStatus struct {
	Name   string
	Status string // "in sync" | "differs" | "missing on instance" | "only on instance"
	OK     bool
}

// ---- tenant pages ----

func (s *Server) consoleTenants(w http.ResponseWriter, r *http.Request) {
	tenants, err := s.Reg.List(r.Context())
	if err != nil {
		s.renderConsole(w, "tenants", pageData{Title: "Tenants", Err: err.Error()})
		return
	}
	views := make([]tenantView, 0, len(tenants))
	for _, t := range tenants {
		views = append(views, s.tenantViewOf(r.Context(), t))
	}
	s.renderConsole(w, "tenants", pageData{
		Title:   "Tenants",
		Tenants: views,
		Msg:     r.URL.Query().Get("msg"),
		Err:     r.URL.Query().Get("err"),
	})
}

func (s *Server) tenantViewOf(ctx context.Context, t registry.Tenant) tenantView {
	v := tenantView{
		Name:      t.Name,
		App:       t.App,
		Status:    t.Status,
		Region:    t.Region,
		Disabled:  t.Disabled,
		CreatedAt: t.CreatedAt.Format("2006-01-02 15:04"),
	}
	if t.OwnerUserID != nil {
		if u, err := s.Reg.GetUserByID(ctx, *t.OwnerUserID); err == nil {
			v.Owner = u.Email
		}
	}
	return v
}

func (s *Server) consoleTenantDetail(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	t, err := s.Reg.Get(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		http.Redirect(w, r, "/?err="+url.QueryEscape("tenant not found"), http.StatusSeeOther)
		return
	}
	if err != nil {
		s.renderConsole(w, "tenant", pageData{Title: name, Err: err.Error()})
		return
	}
	d := &tenantDetail{
		tenantView:    s.tenantViewOf(r.Context(), t),
		MachineID:     t.MachineID,
		AdminEmail:    t.AdminEmail,
		AdminPassword: t.AdminPW,
		AdminURL:      s.tenantBaseURL(r, t.Name) + "/_/",
		LastError:     t.LastError,
		ProvReady:     s.Prov != nil,
	}
	if infos, err := s.Reg.ListHookInfo(r.Context(), t.Name); err == nil {
		d.Hooks = infos
	}
	if ts, ok := s.Reg.HookSyncedAt(r.Context(), t.Name); ok {
		d.LastSync = ts.Format("2006-01-02 15:04:05 MST")
	}
	// Drift check is explicit (?check=1) because it calls out to the instance
	// (waking a stopped Machine), so we don't do it on every page view.
	if r.URL.Query().Get("check") == "1" {
		d.Drift = s.checkHookDrift(r.Context(), t)
	}
	// Image freshness is a live Machines API call; best-effort.
	if s.Prov != nil {
		if cur, err := s.Prov.TenantImage(r.Context(), t.App); err != nil {
			d.ImageErr = err.Error()
		} else {
			d.ImageCurrent = cur
			d.ImageTarget = s.Cfg.TenantImage
			d.ImageOutdated = s.Cfg.TenantImage != "" && cur != s.Cfg.TenantImage
		}
	}
	s.renderConsole(w, "tenant", pageData{
		Title:  name,
		Tenant: d,
		Msg:    r.URL.Query().Get("msg"),
		Err:    r.URL.Query().Get("err"),
	})
}

func (s *Server) consoleCreate(w http.ResponseWriter, r *http.Request) {
	spec := createSpec{
		name:   r.FormValue("name"),
		region: r.FormValue("region"),
	}
	if owner := r.FormValue("owner_email"); owner != "" {
		u, err := s.Reg.GetUserByEmail(r.Context(), owner)
		if err != nil {
			consoleRedirect(w, r, "/", "", "unknown owner_email (register the user first)")
			return
		}
		spec.owner = &u.ID
		spec.adminEmail = u.Email
	}
	if !nameRe.MatchString(spec.name) {
		consoleRedirect(w, r, "/", "", "name must be DNS-safe: lowercase alphanumeric and hyphens, 1-30 chars")
		return
	}
	if s.Prov == nil {
		consoleRedirect(w, r, "/", "", "provisioning not configured on this control plane")
		return
	}
	if spec.region == "" {
		spec.region = s.Cfg.DefaultRegion
	}
	if err := s.Reg.Create(r.Context(), registry.Tenant{
		Name:        spec.name,
		App:         config.AppPrefix + spec.name,
		Region:      spec.region,
		Status:      registry.StatusProvisioning,
		OwnerUserID: spec.owner,
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		if _, ok := s.Reg.ByName(spec.name); ok {
			consoleRedirect(w, r, "/", "", "tenant already exists")
			return
		}
		consoleRedirect(w, r, "/", "", "failed to reserve tenant: "+err.Error())
		return
	}
	// Provision in the background so the page returns promptly; the operator
	// watches status transition on the tenants list / detail page.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := s.provision(ctx, spec); err != nil {
			log.Printf("console: provision %s failed: %v", spec.name, err)
		}
	}()
	consoleRedirect(w, r, "/tenants/"+spec.name, "provisioning "+spec.name+"…", "")
}

func (s *Server) consoleMachineAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		t, err := s.Reg.Get(r.Context(), name)
		if err != nil {
			consoleRedirect(w, r, "/", "", "tenant not found")
			return
		}
		if s.Prov == nil {
			consoleRedirect(w, r, "/tenants/"+name, "", "provisioning not configured")
			return
		}
		switch action {
		case "start":
			err = s.Prov.StartTenant(r.Context(), t.App)
		case "stop":
			err = s.Prov.StopTenant(r.Context(), t.App)
		case "restart":
			err = s.Prov.RestartTenant(r.Context(), t.App)
		}
		if err != nil {
			consoleRedirect(w, r, "/tenants/"+name, "", action+" failed: "+err.Error())
			return
		}
		consoleRedirect(w, r, "/tenants/"+name, action+" ok", "")
	}
}

func (s *Server) consoleSetDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if err := s.Reg.SetTenantDisabled(r.Context(), name, disabled); err != nil {
			consoleRedirect(w, r, "/tenants/"+name, "", "failed: "+err.Error())
			return
		}
		word := "enabled"
		if disabled {
			word = "disabled"
		}
		consoleRedirect(w, r, "/tenants/"+name, name+" "+word, "")
	}
}

func (s *Server) consoleUpgrade(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	t, err := s.Reg.Get(r.Context(), name)
	if err != nil {
		consoleRedirect(w, r, "/", "", "tenant not found")
		return
	}
	if s.Prov == nil {
		consoleRedirect(w, r, "/tenants/"+name, "", "provisioning not configured")
		return
	}
	target := s.Cfg.TenantImage
	if target == "" {
		consoleRedirect(w, r, "/tenants/"+name, "", "TENANT_IMAGE not configured")
		return
	}
	cur, err := s.Prov.TenantImage(r.Context(), t.App)
	if err != nil {
		consoleRedirect(w, r, "/tenants/"+name, "", "read tenant image: "+err.Error())
		return
	}
	if cur == target {
		consoleRedirect(w, r, "/tenants/"+name, "already up to date", "")
		return
	}
	if _, err := s.Prov.UpdateTenantImage(r.Context(), t.App, target); err != nil {
		consoleRedirect(w, r, "/tenants/"+name, "", "upgrade failed: "+err.Error())
		return
	}
	consoleRedirect(w, r, "/tenants/"+name, "upgraded to "+target, "")
}

func (s *Server) consoleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	force := r.FormValue("force") == "true"
	t, err := s.Reg.Get(r.Context(), name)
	if errors.Is(err, registry.ErrNotFound) {
		consoleRedirect(w, r, "/", "", "tenant not found")
		return
	}
	if err != nil {
		consoleRedirect(w, r, "/", "", err.Error())
		return
	}
	if s.Prov != nil {
		if err := s.Prov.DeleteTenant(r.Context(), t.App); err != nil && !force {
			consoleRedirect(w, r, "/tenants/"+name, "",
				"destroy failed: "+err.Error()+" (use Force delete to remove the record anyway)")
			return
		}
	}
	if err := s.Reg.Delete(r.Context(), name); err != nil && !errors.Is(err, registry.ErrNotFound) {
		consoleRedirect(w, r, "/tenants/"+name, "", err.Error())
		return
	}
	consoleRedirect(w, r, "/", name+" deleted", "")
}

// ---- hooks + templates ----

// consoleHookEditor renders the create (/hooks/new) or edit
// (/hooks/edit/{file}) page. Edit prefills the file's stored content.
func (s *Server) consoleHookEditor(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.Reg.Get(r.Context(), name); err != nil {
		consoleRedirect(w, r, "/", "", "tenant not found")
		return
	}
	file := r.PathValue("file")
	ed := &hookEditor{TenantName: name, Filename: file, IsNew: file == ""}
	if file != "" {
		hooks, err := s.Reg.ListHooks(r.Context(), name)
		if err != nil {
			consoleRedirect(w, r, "/tenants/"+name, "", err.Error())
			return
		}
		content, ok := hooks[file]
		if !ok {
			consoleRedirect(w, r, "/tenants/"+name, "", "file not found: "+file)
			return
		}
		ed.Content = content
	}
	title := "New file · " + name
	if !ed.IsNew {
		title = ed.Filename + " · " + name
	}
	s.renderConsole(w, "hookedit", pageData{Title: title, Editor: ed})
}

// consoleHookSave upserts a hook/template into the registry. On a validation
// error it re-renders the editor with the submitted content so nothing is lost.
func (s *Server) consoleHookSave(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	filename := strings.TrimSpace(r.FormValue("filename"))
	content := r.FormValue("content")
	ed := &hookEditor{TenantName: name, Filename: filename, Content: content, IsNew: r.FormValue("is_new") == "true"}
	rerender := func(msg string) {
		s.renderConsole(w, "hookedit", pageData{Title: "Edit · " + name, Err: msg, Editor: ed})
	}
	if _, err := s.Reg.Get(r.Context(), name); err != nil {
		consoleRedirect(w, r, "/", "", "tenant not found")
		return
	}
	if !validHookName(filename) {
		rerender("invalid name: must be a *.pb.js hook or a views/*.html template, and not use the reserved platform_ prefix")
		return
	}
	if len(content) > maxHookSize {
		rerender(fmt.Sprintf("file exceeds %d bytes", maxHookSize))
		return
	}
	if err := s.Reg.PutHook(r.Context(), name, filename, content); err != nil {
		rerender(err.Error())
		return
	}
	consoleRedirect(w, r, "/tenants/"+name, "saved "+filename+" — run Sync to apply on the instance", "")
}

func (s *Server) consoleHookDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	file := r.PathValue("file")
	if err := s.Reg.DeleteHook(r.Context(), name, file); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			consoleRedirect(w, r, "/tenants/"+name, "", "file not found")
			return
		}
		consoleRedirect(w, r, "/tenants/"+name, "", err.Error())
		return
	}
	consoleRedirect(w, r, "/tenants/"+name, "deleted "+file+" — run Sync to apply on the instance", "")
}

// consoleHookSync pushes the tenant's full stored hook set to the instance
// (waking it if needed), records the sync time, and optionally restarts.
func (s *Server) consoleHookSync(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	t, err := s.Reg.Get(r.Context(), name)
	if err != nil {
		consoleRedirect(w, r, "/", "", "tenant not found")
		return
	}
	hooks, err := s.Reg.ListHooks(r.Context(), name)
	if err != nil {
		consoleRedirect(w, r, "/tenants/"+name, "", err.Error())
		return
	}
	if err := s.pushHooks(r.Context(), t, hooks); err != nil {
		consoleRedirect(w, r, "/tenants/"+name, "", "sync failed: "+err.Error())
		return
	}
	_ = s.Reg.SetHookSynced(r.Context(), name)
	msg := fmt.Sprintf("synced %d file(s) to the instance", len(hooks))
	if r.FormValue("restart") == "true" && s.Prov != nil {
		if err := s.Prov.RestartTenant(r.Context(), t.App); err != nil {
			consoleRedirect(w, r, "/tenants/"+name, "", "synced, but restart failed: "+err.Error())
			return
		}
		msg += " and restarted"
	}
	consoleRedirect(w, r, "/tenants/"+name, msg, "")
}

// checkHookDrift compares the registry's stored hook set against the instance's
// live set (by sha256). The registry is the editable source of truth; this only
// reports whether the instance matches it so the operator can Sync to align.
func (s *Server) checkHookDrift(ctx context.Context, t registry.Tenant) *driftReport {
	rep := &driftReport{}
	reg, err := s.Reg.ListHooks(ctx, t.Name)
	if err != nil {
		rep.Note = "could not read stored hooks: " + err.Error()
		return rep
	}
	inst, err := s.fetchHooks(ctx, t)
	if err != nil {
		if errors.Is(err, errUnsupported) {
			rep.Note = "this instance predates drift checks — upgrade its image (Upgrade below) to enable"
		} else {
			rep.Note = "could not reach the instance: " + err.Error()
		}
		return rep
	}
	rep.Available = true
	rep.Files, rep.Drifted = compareHooks(reg, inst)
	return rep
}

// compareHooks diffs stored content (hashed here) against instance sha256
// digests, returning a sorted per-file status list and whether anything drifted.
func compareHooks(reg map[string]string, instHashes map[string]string) ([]hookFileStatus, bool) {
	names := map[string]struct{}{}
	for n := range reg {
		names[n] = struct{}{}
	}
	for n := range instHashes {
		names[n] = struct{}{}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	var out []hookFileStatus
	drifted := false
	for _, n := range sorted {
		content, inReg := reg[n]
		ih, inInst := instHashes[n]
		st := hookFileStatus{Name: n}
		switch {
		case inReg && inInst:
			sum := sha256.Sum256([]byte(content))
			if hex.EncodeToString(sum[:]) == ih {
				st.Status, st.OK = "in sync", true
			} else {
				st.Status = "differs"
			}
		case inReg && !inInst:
			st.Status = "missing on instance"
		default: // on instance, not in registry
			st.Status = "only on instance"
		}
		if !st.OK {
			drifted = true
		}
		out = append(out, st)
	}
	return out, drifted
}

// ---- user pages ----

func (s *Server) consoleUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.Reg.ListUsers(r.Context())
	if err != nil {
		s.renderConsole(w, "users", pageData{Title: "Users", Err: err.Error()})
		return
	}
	views := make([]userView, 0, len(users))
	for _, u := range users {
		n, _ := s.Reg.CountByOwner(r.Context(), u.ID)
		views = append(views, userView{
			Email:     u.Email,
			Instances: n,
			Limit:     u.InstanceLimit,
			Disabled:  u.Disabled,
			CreatedAt: u.CreatedAt.Format("2006-01-02 15:04"),
		})
	}
	s.renderConsole(w, "users", pageData{
		Title: "Users",
		Users: views,
		Msg:   r.URL.Query().Get("msg"),
		Err:   r.URL.Query().Get("err"),
	})
}

func (s *Server) consoleUserDisabled(disabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		email := r.PathValue("email")
		u, err := s.Reg.GetUserByEmail(r.Context(), email)
		if err != nil {
			consoleRedirect(w, r, "/users", "", "user not found")
			return
		}
		n, err := s.Reg.SetUserDisabled(r.Context(), u.ID, disabled)
		if err != nil {
			consoleRedirect(w, r, "/users", "", "failed: "+err.Error())
			return
		}
		word := "enabled"
		if disabled {
			word = "disabled"
		}
		consoleRedirect(w, r, "/users", fmt.Sprintf("%s %s (%d instances affected)", u.Email, word, n), "")
	}
}

// ---- helpers ----

func (s *Server) renderConsole(w http.ResponseWriter, name string, data pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.console.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("console: render %s: %v", name, err)
	}
}

// consoleRedirect issues a POST-redirect-GET to path with a flash message or
// error carried in the query string.
func consoleRedirect(w http.ResponseWriter, r *http.Request, path, msg, errMsg string) {
	q := url.Values{}
	if msg != "" {
		q.Set("msg", msg)
	}
	if errMsg != "" {
		q.Set("err", errMsg)
	}
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}
