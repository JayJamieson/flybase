package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jayjamieson/flybase/internal/config"
	"github.com/jayjamieson/flybase/internal/registry"
)

func sha(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }

// seedTenant inserts a healthy tenant row for console tests.
func seedTenant(t *testing.T, s *Server, name string) {
	t.Helper()
	if err := s.Reg.Create(context.Background(), registry.Tenant{
		Name: name, App: "pb-" + name, Region: "iad",
		Status: registry.StatusHealthy, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed %s: %v", name, err)
	}
}

// postForm posts a urlencoded form with the session cookie.
func postForm(t *testing.T, mux http.Handler, cookie *http.Cookie, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// newTestConsole builds a Server with the admin console mux wired up.
func newTestConsole(t *testing.T, prov Provisioner) (*Server, http.Handler) {
	t.Helper()
	s, _ := newTestServer(t, prov)
	mux := s.ConsoleMux()
	if mux == nil {
		t.Fatal("ConsoleMux returned nil (template parse failed)")
	}
	return s, mux
}

// login performs the token->cookie exchange and returns the session cookie.
func login(t *testing.T, mux http.Handler, token string) *http.Cookie {
	t.Helper()
	form := url.Values{"token": {token}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login: want 303, got %d (%s)", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == consoleCookie && c.Value != "" {
			return c
		}
	}
	t.Fatal("login: no session cookie set")
	return nil
}

func TestConsoleRequiresLogin(t *testing.T) {
	_, mux := newTestConsole(t, &mockProv{})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("unauthenticated / want redirect to /login, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestConsoleLoginWrongToken(t *testing.T) {
	_, mux := newTestConsole(t, &mockProv{})
	form := url.Values{"token": {"nope"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "invalid admin token") {
		t.Fatalf("wrong token: want 200 with error, got %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == consoleCookie && c.Value != "" {
			t.Fatal("wrong token must not set a session cookie")
		}
	}
}

func TestConsoleLoginDisabledWhenNoToken(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	s.Cfg.PlatformAdminToken = ""
	form := url.Values{"token": {"anything"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "PLATFORM_ADMIN_TOKEN is not configured") {
		t.Fatalf("no-token login: want 200 disabled message, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestConsoleTenantsPageAfterLogin(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	// Seed a tenant so the table renders a row.
	if err := s.Reg.Create(context.Background(), registry.Tenant{
		Name: "alice", App: "pb-alice", Region: "iad",
		Status: registry.StatusHealthy, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cookie := login(t, mux, testAdminToken)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tenants page: want 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "alice") || !strings.Contains(body, "Create tenant") {
		t.Fatalf("tenants page missing expected content:\n%s", body)
	}
}

func TestConsoleCreateReservesTenant(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	cookie := login(t, mux, testAdminToken)

	form := url.Values{"name": {"bob"}, "region": {"iad"}}
	req := httptest.NewRequest(http.MethodPost, "/tenants", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create: want 303, got %d (%s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/tenants/bob") {
		t.Fatalf("create redirect: want /tenants/bob..., got %q", loc)
	}
	if _, ok := s.Reg.ByName("bob"); !ok {
		t.Fatal("create did not reserve tenant 'bob' in the registry")
	}
}

func TestConsoleDisableEnableTenant(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	if err := s.Reg.Create(context.Background(), registry.Tenant{
		Name: "carol", App: "pb-carol", Region: "iad",
		Status: registry.StatusHealthy, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cookie := login(t, mux, testAdminToken)

	post := func(path string) {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: want 303, got %d", path, rec.Code)
		}
	}

	post("/tenants/carol/disable")
	if tt, _ := s.Reg.Get(context.Background(), "carol"); !tt.Disabled {
		t.Fatal("disable did not set Disabled=true")
	}
	post("/tenants/carol/enable")
	if tt, _ := s.Reg.Get(context.Background(), "carol"); tt.Disabled {
		t.Fatal("enable did not set Disabled=false")
	}
}

func TestConsoleActionRequiresAuth(t *testing.T) {
	// A mutating POST without a session cookie must be rejected (redirected to
	// login), not executed.
	s, mux := newTestConsole(t, &mockProv{})
	if err := s.Reg.Create(context.Background(), registry.Tenant{
		Name: "dave", App: "pb-dave", Region: "iad",
		Status: registry.StatusHealthy, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/tenants/dave/disable", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("unauth action: want redirect to /login, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if tt, _ := s.Reg.Get(context.Background(), "dave"); tt.Disabled {
		t.Fatal("unauthenticated disable must not mutate the tenant")
	}
}

func TestCompareHooks(t *testing.T) {
	reg := map[string]string{
		"a.pb.js":      "AAA",
		"views/p.html": "<p>hi</p>",
		"gone.pb.js":   "x",
	}
	inst := map[string]string{
		"a.pb.js":      sha("AAA"),       // in sync
		"views/p.html": sha("DIFFERENT"), // differs
		"extra.pb.js":  sha("z"),         // only on instance
		// gone.pb.js absent -> missing on instance
	}
	files, drifted := compareHooks(reg, inst)
	if !drifted {
		t.Fatal("expected drift")
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.Name] = f.Status
	}
	want := map[string]string{
		"a.pb.js":      "in sync",
		"views/p.html": "differs",
		"gone.pb.js":   "missing on instance",
		"extra.pb.js":  "only on instance",
	}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("%s: status %q, want %q", name, got[name], w)
		}
	}

	// Identical sets do not drift.
	if _, d := compareHooks(map[string]string{"a.pb.js": "AAA"}, map[string]string{"a.pb.js": sha("AAA")}); d {
		t.Error("identical sets should not report drift")
	}
}

func TestConsoleHookSaveListDelete(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	seedTenant(t, s, "alice")
	cookie := login(t, mux, testAdminToken)

	// Save a hook.
	rec := postForm(t, mux, cookie, "/tenants/alice/hooks/save",
		url.Values{"filename": {"app.pb.js"}, "content": {"routerAdd('GET','/x',()=>{})"}, "is_new": {"true"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: want 303, got %d (%s)", rec.Code, rec.Body.String())
	}
	hooks, _ := s.Reg.ListHooks(context.Background(), "alice")
	if hooks["app.pb.js"] == "" {
		t.Fatal("hook not stored in registry")
	}

	// Detail page lists it with edit/delete controls.
	req := httptest.NewRequest(http.MethodGet, "/tenants/alice", nil)
	req.AddCookie(cookie)
	dr := httptest.NewRecorder()
	mux.ServeHTTP(dr, req)
	if !strings.Contains(dr.Body.String(), "app.pb.js") || !strings.Contains(dr.Body.String(), "/hooks/edit/app.pb.js") {
		t.Fatalf("detail page missing hook or edit link:\n%s", dr.Body.String())
	}

	// Delete it.
	dl := postForm(t, mux, cookie, "/tenants/alice/hooks/delete/app.pb.js", nil)
	if dl.Code != http.StatusSeeOther {
		t.Fatalf("delete: want 303, got %d", dl.Code)
	}
	if hooks, _ := s.Reg.ListHooks(context.Background(), "alice"); len(hooks) != 0 {
		t.Fatal("hook not deleted from registry")
	}
}

func TestConsoleHookSaveRejectsReservedName(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	seedTenant(t, s, "alice")
	cookie := login(t, mux, testAdminToken)

	rec := postForm(t, mux, cookie, "/tenants/alice/hooks/save",
		url.Values{"filename": {"platform_x.pb.js"}, "content": {"//x"}, "is_new": {"true"}})
	// Re-renders the editor (200) with an error, and stores nothing.
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "reserved platform_") {
		t.Fatalf("reserved name: want 200 editor w/ error, got %d", rec.Code)
	}
	if hooks, _ := s.Reg.ListHooks(context.Background(), "alice"); len(hooks) != 0 {
		t.Fatal("reserved-name hook must not be stored")
	}
}

func TestConsoleHookSyncRecordsTime(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	seedTenant(t, s, "alice")
	if err := s.Reg.PutHook(context.Background(), "alice", "app.pb.js", "//x"); err != nil {
		t.Fatalf("put: %v", err)
	}
	var pushed map[string]string
	s.pushHooks = func(_ context.Context, _ registry.Tenant, h map[string]string) error { pushed = h; return nil }
	cookie := login(t, mux, testAdminToken)

	if _, ok := s.Reg.HookSyncedAt(context.Background(), "alice"); ok {
		t.Fatal("should have no sync time before syncing")
	}
	rec := postForm(t, mux, cookie, "/tenants/alice/hooks/sync", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("sync: want 303, got %d", rec.Code)
	}
	if pushed["app.pb.js"] != "//x" {
		t.Fatal("sync did not push the stored hook set")
	}
	if _, ok := s.Reg.HookSyncedAt(context.Background(), "alice"); !ok {
		t.Fatal("sync did not record a sync time")
	}
}

func TestConsoleDriftCheckRenders(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	seedTenant(t, s, "alice")
	_ = s.Reg.PutHook(context.Background(), "alice", "app.pb.js", "AAA")
	// Instance reports a different hash -> drift.
	s.fetchHooks = func(context.Context, registry.Tenant) (map[string]string, error) {
		return map[string]string{"app.pb.js": sha("BBB")}, nil
	}
	cookie := login(t, mux, testAdminToken)

	req := httptest.NewRequest(http.MethodGet, "/tenants/alice?check=1", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Drifted") || !strings.Contains(body, "differs") {
		t.Fatalf("drift page missing drift report:\n%s", body)
	}
	if !strings.Contains(body, "Sync now to align") {
		t.Fatal("drift page should offer 'Sync now to align'")
	}
}

func TestConsoleDriftCheckUnsupportedInstance(t *testing.T) {
	s, mux := newTestConsole(t, &mockProv{})
	seedTenant(t, s, "alice")
	s.fetchHooks = func(context.Context, registry.Tenant) (map[string]string, error) { return nil, errUnsupported }
	cookie := login(t, mux, testAdminToken)

	req := httptest.NewRequest(http.MethodGet, "/tenants/alice?check=1", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "predates drift checks") {
		t.Fatalf("expected upgrade hint for old instance:\n%s", rec.Body.String())
	}
}

func TestConsoleControlPlaneHostIsPlatformRoot(t *testing.T) {
	s := &Server{Cfg: &config.Config{
		RouterMode:       config.RouterModeSubdomain,
		BaseDomain:       "flybase.example.com",
		ControlPlaneHost: "api-flybase.example.com",
		SelfApp:          "pbplatform",
	}}
	cases := map[string]bool{
		"api-flybase.example.com":      true,  // control-plane host -> landing
		"flybase.example.com":          true,  // base domain -> landing
		"pbplatform.fly.dev":           true,  // fly.dev fallback -> landing
		"alice.flybase.example.com":    false, // a tenant -> not platform root
		"api-flybase.example.com:8080": true,  // host:port still matches
	}
	for host, want := range cases {
		if got := s.isPlatformRoot(host); got != want {
			t.Errorf("isPlatformRoot(%q) = %v, want %v", host, got, want)
		}
	}
}
