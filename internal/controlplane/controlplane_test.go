package controlplane

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jayjamieson/flybase/internal/assets"
	"github.com/jayjamieson/flybase/internal/config"
	"github.com/jayjamieson/flybase/internal/flyclient"
	"github.com/jayjamieson/flybase/internal/registry"
)

// mockProv records calls and returns canned provisioning results.
type mockProv struct {
	mu        sync.Mutex
	created   []string
	deleted   []string
	actions   []string // "start:pb-x" etc.
	upgraded  []string // apps upgraded via UpdateTenantImage
	image     string   // current image reported by TenantImage (default set below)
	failWith  error
	actionErr error
	deleteErr error
}

func (m *mockProv) CreateTenant(_ context.Context, name, _, adminEmail, adminPW string) (flyclient.Provisioned, error) {
	m.mu.Lock()
	m.created = append(m.created, name)
	m.mu.Unlock()
	if m.failWith != nil {
		return flyclient.Provisioned{}, m.failWith
	}
	if adminEmail == "" {
		adminEmail = "admin@" + name + ".local"
	}
	if adminPW == "" {
		adminPW = "secret-pw"
	}
	return flyclient.Provisioned{
		App:        config.AppPrefix + name,
		MachineID:  "m-" + name,
		FlycastIP:  "fdaa::1",
		AdminEmail: adminEmail,
		AdminPW:    adminPW,
		AdminToken: "admtok-" + name,
	}, nil
}

func (m *mockProv) DeleteTenant(_ context.Context, app string) error {
	m.mu.Lock()
	m.deleted = append(m.deleted, app)
	m.mu.Unlock()
	return m.deleteErr
}

func (m *mockProv) MachineState(context.Context, string) (string, error) { return "started", nil }

func (m *mockProv) recordAction(action, app string) error {
	m.mu.Lock()
	m.actions = append(m.actions, action+":"+app)
	m.mu.Unlock()
	return m.actionErr
}

func (m *mockProv) TenantImage(context.Context, string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.image == "" {
		return "registry.fly.io/pb-tenant-image:old", nil
	}
	return m.image, nil
}

func (m *mockProv) UpdateTenantImage(_ context.Context, app, image string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actionErr != nil {
		return "", m.actionErr
	}
	m.upgraded = append(m.upgraded, app)
	m.image = image
	return "m-upgraded", nil
}

func (m *mockProv) StartTenant(_ context.Context, app string) error {
	return m.recordAction("start", app)
}
func (m *mockProv) StopTenant(_ context.Context, app string) error {
	return m.recordAction("stop", app)
}
func (m *mockProv) RestartTenant(_ context.Context, app string) error {
	return m.recordAction("restart", app)
}

func newTestServer(t *testing.T, prov Provisioner) (*Server, http.Handler) {
	t.Helper()
	reg, err := registry.Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() { reg.Close() })
	cfg := &config.Config{RouterMode: config.RouterModePath, SelfApp: "pbplatform", DefaultRegion: "iad", PlatformAdminToken: testAdminToken}
	s := New(reg, prov, cfg)
	s.checkHealth = func(context.Context, string) error { return nil } // skip Flycast poll
	// Ingress stub: any tenant path that isn't /api resolves here.
	ingress := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot) // sentinel so we can tell it was hit
	})
	base := s.PublicMux(ingress)
	// Inject the admin token for functional tests so they exercise the real
	// (fail-closed) handlers without threading the header through every call.
	// Dedicated auth behavior is covered by TestAdminAuthEnforced.
	authed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			r.Header.Set("Authorization", "Bearer "+testAdminToken)
		}
		base.ServeHTTP(w, r)
	})
	return s, authed
}

const testAdminToken = "test-admin"

func TestCreateWaitReturnsURLsAndCreds(t *testing.T) {
	prov := &mockProv{}
	_, mux := newTestServer(t, prov)

	req := httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"alice"}`))
	req.Host = "pbplatform.fly.dev"
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}
	var resp tenantResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Status != registry.StatusHealthy {
		t.Errorf("status=%s want healthy", resp.Status)
	}
	if resp.AdminURL != "https://pbplatform.fly.dev/alice/_/" {
		t.Errorf("admin_url=%s", resp.AdminURL)
	}
	if resp.APIURL != "https://pbplatform.fly.dev/alice/api/" {
		t.Errorf("api_url=%s", resp.APIURL)
	}
	if resp.AdminPass != "secret-pw" || resp.AdminUser != "admin@alice.local" {
		t.Errorf("creds not returned: %+v", resp)
	}
	if resp.MachineID != "m-alice" {
		t.Errorf("machine_id=%s", resp.MachineID)
	}
}

func TestCreateValidationAndDuplicate(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})

	// Invalid name.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants", strings.NewReader(`{"name":"Bad Name"}`)))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid name status=%d", rr.Code)
	}

	// First create (wait) succeeds.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"alice"}`)))
	if rr.Code != http.StatusOK {
		t.Fatalf("first create status=%d body=%s", rr.Code, rr.Body.String())
	}
	// Duplicate → 409.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"alice"}`)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate status=%d", rr.Code)
	}
}

func TestListGetDeleteFlow(t *testing.T) {
	prov := &mockProv{}
	_, mux := newTestServer(t, prov)

	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"alice"}`)))

	// GET one.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/alice", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("get status=%d", rr.Code)
	}
	// Get must NOT leak the admin password.
	if strings.Contains(rr.Body.String(), "secret-pw") {
		t.Errorf("GET leaked admin password: %s", rr.Body.String())
	}

	// LIST.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants", nil))
	var list []tenantResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("list decode: %v", err)
	}
	if len(list) != 1 || list[0].Name != "alice" {
		t.Fatalf("list=%+v", list)
	}

	// DELETE.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/tenants/alice", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("delete status=%d", rr.Code)
	}
	if len(prov.deleted) != 1 || prov.deleted[0] != "pb-alice" {
		t.Errorf("provisioner delete not called: %+v", prov.deleted)
	}
	// GET after delete → 404.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/alice", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("get-after-delete status=%d", rr.Code)
	}
}

func TestCredentialsEndpoint(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"alice"}`)))

	// GET must not leak the password...
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/alice", nil))
	if strings.Contains(rr.Body.String(), "secret-pw") {
		t.Fatalf("GET leaked password")
	}

	// ...but the credentials endpoint returns it explicitly.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/alice/credentials", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("creds status=%d body=%s", rr.Code, rr.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["admin_email"] != "admin@alice.local" || got["admin_password"] != "secret-pw" {
		t.Fatalf("creds body=%v", got)
	}

	// Unknown tenant → 404.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/ghost/credentials", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("ghost creds status=%d", rr.Code)
	}
}

func TestIngressCatchAll(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	rr := httptest.NewRecorder()
	// A non-/api path must fall through to the ingress stub (418 sentinel).
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/alice/api/health", nil))
	if rr.Code != http.StatusTeapot {
		t.Fatalf("catch-all status=%d want 418 (ingress stub)", rr.Code)
	}
}

// registerUser hits POST /public/register and returns the issued token.
func registerUser(t *testing.T, mux http.Handler, email, pw string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	body := `{"email":"` + email + `","password":"` + pw + `"}`
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/public/register", strings.NewReader(body)))
	if rr.Code != http.StatusCreated {
		t.Fatalf("register %s status=%d body=%s", email, rr.Code, rr.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out["token"] == "" {
		t.Fatalf("register %s no token: %s", email, rr.Body.String())
	}
	return out["token"]
}

// userReq builds a public-plane request carrying a user bearer token.
func userReq(method, target, token, body string) *http.Request {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestPublicRegisterLoginAndCreate(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	tok := registerUser(t, mux, "alice@example.com", "hunter2hunter")

	// Login returns a (fresh) token too.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/public/login",
		strings.NewReader(`{"email":"alice@example.com","password":"hunter2hunter"}`)))
	if rr.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", rr.Code, rr.Body.String())
	}

	// Create an instance with a chosen PB password.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"myapp","password":"pbpassword1"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	// PB superuser identity = the user's own email + chosen password.
	if resp.AdminUser != "alice@example.com" || resp.AdminPass != "pbpassword1" {
		t.Fatalf("PB creds not user-seeded: %+v", resp)
	}

	// List shows exactly the caller's instance.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances", tok, ""))
	var list []tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if len(list) != 1 || list[0].Name != "myapp" {
		t.Fatalf("list=%+v", list)
	}

	// Unauthenticated create is rejected.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances", "flyu_bogus", `{"name":"x"}`))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("bogus-token create status=%d want 401", rr.Code)
	}
}

func TestPublicOwnershipIsolation(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	aTok := registerUser(t, mux, "a@example.com", "passworda1")
	bTok := registerUser(t, mux, "b@example.com", "passwordb1")

	// A creates an instance.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances?wait=true", aTok, `{"name":"aonly","password":"pbpassword1"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("A create status=%d body=%s", rr.Code, rr.Body.String())
	}

	// B cannot see A's instance (404, not 403, so names don't leak).
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances/aonly", bTok, ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("B get A's instance status=%d want 404", rr.Code)
	}
	// B cannot delete it either.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodDelete, "/public/instances/aonly", bTok, ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("B delete A's instance status=%d want 404", rr.Code)
	}
	// B's own list is empty.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances", bTok, ""))
	var list []tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if len(list) != 0 {
		t.Fatalf("B list should be empty, got %+v", list)
	}
}

func TestPublicQuota(t *testing.T) {
	s, mux := newTestServer(t, &mockProv{})
	tok := registerUser(t, mux, "q@example.com", "passwordq1")
	if err := s.Reg.SetUserLimit(context.Background(), "q@example.com", 2); err != nil {
		t.Fatalf("set limit: %v", err)
	}
	for i, name := range []string{"one", "two"} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"`+name+`","password":"pbpassword1"}`))
		if rr.Code != http.StatusOK {
			t.Fatalf("create #%d status=%d body=%s", i+1, rr.Code, rr.Body.String())
		}
	}
	// Third exceeds the limit.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"three","password":"pbpassword1"}`))
	if rr.Code != http.StatusConflict {
		t.Fatalf("over-quota status=%d want 409 body=%s", rr.Code, rr.Body.String())
	}
}

func TestMachineControl(t *testing.T) {
	prov := &mockProv{}
	_, mux := newTestServer(t, prov)

	// Admin creates a platform-owned tenant.
	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"adm"}`)))

	for _, action := range []string{"start", "stop", "restart"} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants/adm/"+action, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("admin %s status=%d body=%s", action, rr.Code, rr.Body.String())
		}
	}
	want := []string{"start:pb-adm", "stop:pb-adm", "restart:pb-adm"}
	if strings.Join(prov.actions, ",") != strings.Join(want, ",") {
		t.Fatalf("admin actions=%v want %v", prov.actions, want)
	}

	// Admin machine action on a missing tenant → 404.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants/ghost/start", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("admin start ghost status=%d want 404", rr.Code)
	}
}

func TestUserMachineControlOwnership(t *testing.T) {
	prov := &mockProv{}
	_, mux := newTestServer(t, prov)
	aTok := registerUser(t, mux, "a@example.com", "passworda1")
	bTok := registerUser(t, mux, "b@example.com", "passwordb1")

	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", aTok, `{"name":"aapp","password":"pbpassword1"}`))

	// Owner can restart.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances/aapp/restart", aTok, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("owner restart status=%d body=%s", rr.Code, rr.Body.String())
	}
	// Non-owner cannot (404, no existence leak) and no action is performed.
	prov.mu.Lock()
	before := len(prov.actions)
	prov.mu.Unlock()
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances/aapp/stop", bTok, ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("non-owner stop status=%d want 404", rr.Code)
	}
	prov.mu.Lock()
	after := len(prov.actions)
	prov.mu.Unlock()
	if after != before {
		t.Fatalf("non-owner action leaked through: %v", prov.actions)
	}
}

func TestUserHooksLifecycle(t *testing.T) {
	s, mux := newTestServer(t, &mockProv{})
	// Record hook pushes instead of hitting the network.
	var pushed map[string]string
	pushCalls := 0
	s.pushHooks = func(_ context.Context, _ registry.Tenant, hooks map[string]string) error {
		pushCalls++
		pushed = hooks
		return nil
	}
	tok := registerUser(t, mux, "h@example.com", "passwordh1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"hookapp","password":"pbpassword1"}`))

	// Upload two hooks.
	for _, f := range []string{"one.pb.js", "two.pb.js"} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/hookapp/hooks/"+f, tok, "routerAdd('GET','/"+f+"',()=>{})"))
		if rr.Code != http.StatusOK {
			t.Fatalf("put %s status=%d body=%s", f, rr.Code, rr.Body.String())
		}
	}
	// List shows both (metadata, no content).
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances/hookapp/hooks", tok, ""))
	var infos []registry.HookInfo
	_ = json.Unmarshal(rr.Body.Bytes(), &infos)
	if len(infos) != 2 {
		t.Fatalf("hook list=%+v", infos)
	}

	// Invalid names are rejected by the handler (400); path traversal is
	// additionally neutralized by net/http path cleaning (301 redirect) before
	// it ever reaches the handler.
	for _, tc := range []struct {
		name string
		want int
	}{
		{"nope.txt", http.StatusBadRequest},
		{"platform_x.pb.js", http.StatusBadRequest},
		{"..%2Fevil.pb.js", http.StatusBadRequest},
	} {
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/hookapp/hooks/"+tc.name, tok, "x"))
		if rr.Code != tc.want {
			t.Fatalf("bad name %q status=%d want %d", tc.name, rr.Code, tc.want)
		}
	}

	// Sync pushes the full set.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances/hookapp/hooks/sync", tok, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("sync status=%d body=%s", rr.Code, rr.Body.String())
	}
	if pushCalls != 1 || len(pushed) != 2 {
		t.Fatalf("push not called with full set: calls=%d pushed=%v", pushCalls, pushed)
	}

	// Delete one, then sync again → only one remains.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodDelete, "/public/instances/hookapp/hooks/one.pb.js", tok, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("delete status=%d", rr.Code)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances/hookapp/hooks/sync", tok, ""))
	if len(pushed) != 1 {
		t.Fatalf("after delete pushed=%v want 1", pushed)
	}
}

func TestUserViewTemplateLifecycle(t *testing.T) {
	s, mux := newTestServer(t, &mockProv{})
	var pushed map[string]string
	s.pushHooks = func(_ context.Context, _ registry.Tenant, hooks map[string]string) error {
		pushed = hooks
		return nil
	}
	tok := registerUser(t, mux, "v@example.com", "passwordv1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"viewapp","password":"pbpassword1"}`))

	// A views/*.html template uploads under the wildcard route.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/viewapp/hooks/views/page.html", tok, "<p>{{.name}}</p>"))
	if rr.Code != http.StatusOK {
		t.Fatalf("put template status=%d body=%s", rr.Code, rr.Body.String())
	}

	// Bad template names are rejected before storage.
	for _, tc := range []struct {
		name string
		want int
	}{
		{"views/platform_x.html", http.StatusBadRequest}, // reserved prefix
		{"views/sub/x.html", http.StatusBadRequest},      // nested dir
		{"views/x.txt", http.StatusBadRequest},           // wrong extension
	} {
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/viewapp/hooks/"+tc.name, tok, "x"))
		if rr.Code != tc.want {
			t.Fatalf("bad template %q status=%d want %d", tc.name, rr.Code, tc.want)
		}
	}

	// List shows the stored template by its views/ path.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances/viewapp/hooks", tok, ""))
	var infos []registry.HookInfo
	_ = json.Unmarshal(rr.Body.Bytes(), &infos)
	if len(infos) != 1 || infos[0].Filename != "views/page.html" {
		t.Fatalf("template list=%+v", infos)
	}

	// Sync carries the template in the pushed set...
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances/viewapp/hooks/sync", tok, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("sync status=%d body=%s", rr.Code, rr.Body.String())
	}
	if _, ok := pushed["views/page.html"]; !ok {
		t.Fatalf("pushed set missing template: %v", pushed)
	}

	// ...and delete removes it via the same views/ path.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodDelete, "/public/instances/viewapp/hooks/views/page.html", tok, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("delete template status=%d body=%s", rr.Code, rr.Body.String())
	}
	mux.ServeHTTP(httptest.NewRecorder(), userReq(http.MethodPost, "/public/instances/viewapp/hooks/sync", tok, ""))
	if len(pushed) != 0 {
		t.Fatalf("after delete pushed=%v want empty", pushed)
	}
}

func TestLandingAndInstallScripts(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})

	// Root in path mode serves the landing page with the request host baked in.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "pbplatform.fly.dev"
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("landing status=%d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("landing content-type=%q", ct)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "flybase") || !strings.Contains(body, "https://pbplatform.fly.dev/install.sh") {
		t.Fatalf("landing body missing expected content")
	}
	// Path mode renders the tenant dashboard URL in path form.
	if !strings.Contains(body, "https://pbplatform.fly.dev/myapp/_/") {
		t.Fatalf("path-mode landing missing path-style tenant URL")
	}

	// Install scripts are served as text.
	for _, tc := range []struct{ path, needle string }{
		{"/install.sh", "#!/bin/sh"},
		{"/install.ps1", "flybase installer for Windows"},
	} {
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s status=%d", tc.path, rr.Code)
		}
		if !strings.Contains(rr.Body.String(), tc.needle) {
			t.Fatalf("%s missing %q", tc.path, tc.needle)
		}
	}

	// A tenant path still falls through to the ingress (stub returns 418).
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/somealias/anything", nil))
	if rr.Code != http.StatusTeapot {
		t.Fatalf("tenant path status=%d want 418 (ingress stub)", rr.Code)
	}
}

// In subdomain mode the landing page must render on the dedicated control-plane
// host, show tenant URLs in subdomain form, and keep install commands pointed at
// the control-plane host.
func TestLandingSubdomainMode(t *testing.T) {
	reg, err := registry.Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() { reg.Close() })
	cfg := &config.Config{
		RouterMode:         config.RouterModeSubdomain,
		BaseDomain:         "flybase.jaythedeveloper.tech",
		ControlPlaneHost:   "api-flybase.jaythedeveloper.tech",
		SelfApp:            "pbplatform",
		PlatformAdminToken: testAdminToken,
	}
	s := New(reg, &mockProv{}, cfg)
	ingress := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	mux := s.PublicMux(ingress)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "api-flybase.jaythedeveloper.tech"
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("landing on control-plane host: status=%d (want 200 via isPlatformRoot)", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "https://myapp.flybase.jaythedeveloper.tech/_/") {
		t.Fatalf("subdomain landing missing subdomain tenant URL:\n%s", body)
	}
	if !strings.Contains(body, "https://api-flybase.jaythedeveloper.tech/install.sh") {
		t.Fatalf("subdomain landing should point install at the control-plane host")
	}
}

func TestSubdomainRootDelegatesToIngress(t *testing.T) {
	s, mux := newTestServer(t, &mockProv{})
	// Flip the running server to subdomain mode so a tenant host's bare "/"
	// is proxied to the tenant, not shadowed by the landing page. isPlatformRoot
	// reads s.Cfg live, so mutating it after construction is fine.
	s.Cfg.RouterMode = config.RouterModeSubdomain
	s.Cfg.BaseDomain = "apps.example.com"

	// Platform root shows the landing page.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "apps.example.com"
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "flybase") {
		t.Fatalf("platform root status=%d", rr.Code)
	}

	// A tenant subdomain's root delegates to the ingress (stub -> 418).
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "alice.apps.example.com"
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusTeapot {
		t.Fatalf("tenant root status=%d want 418 (ingress stub)", rr.Code)
	}
}

func TestTenantImageStatusAndUpgrade(t *testing.T) {
	prov := &mockProv{} // TenantImage defaults to ...:old
	s, mux := newTestServer(t, prov)
	s.Cfg.TenantImage = "registry.fly.io/pb-tenant-image:new"

	// Provision a tenant (admin plane).
	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"img"}`)))

	get := func(path, method string) map[string]any {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d body=%s", method, path, rr.Code, rr.Body.String())
		}
		var m map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return m
	}

	// Status: running the old image while the target is new -> outdated.
	st := get("/api/tenants/img/image", http.MethodGet)
	if st["current"] != "registry.fly.io/pb-tenant-image:old" || st["target"] != "registry.fly.io/pb-tenant-image:new" {
		t.Fatalf("image status=%v", st)
	}
	if st["outdated"] != true {
		t.Fatalf("expected outdated=true, got %v", st)
	}

	// Upgrade applies the target image in place.
	up := get("/api/tenants/img/upgrade", http.MethodPost)
	if up["upgraded"] != true || up["image"] != "registry.fly.io/pb-tenant-image:new" {
		t.Fatalf("upgrade=%v", up)
	}
	if len(prov.upgraded) != 1 || prov.upgraded[0] != "pb-img" {
		t.Fatalf("prov.upgraded=%v", prov.upgraded)
	}

	// Now current == target: no longer outdated, and re-upgrade is a no-op.
	if st := get("/api/tenants/img/image", http.MethodGet); st["outdated"] != false {
		t.Fatalf("expected outdated=false after upgrade, got %v", st)
	}
	if up := get("/api/tenants/img/upgrade", http.MethodPost); up["upgraded"] != false {
		t.Fatalf("expected upgraded=false on re-upgrade, got %v", up)
	}
}

func TestHooksSyncRestart(t *testing.T) {
	prov := &mockProv{}
	s, mux := newTestServer(t, prov)
	s.pushHooks = func(context.Context, registry.Tenant, map[string]string) error { return nil }
	tok := registerUser(t, mux, "r@example.com", "passwordr1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"rapp","password":"pbpassword1"}`))

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances/rapp/hooks/sync?restart=true", tok, ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("sync?restart status=%d body=%s", rr.Code, rr.Body.String())
	}
	if len(prov.actions) != 1 || prov.actions[0] != "restart:pb-rapp" {
		t.Fatalf("restart not triggered: %v", prov.actions)
	}
}

func TestHooksOwnershipIsolation(t *testing.T) {
	s, mux := newTestServer(t, &mockProv{})
	s.pushHooks = func(context.Context, registry.Tenant, map[string]string) error { return nil }
	aTok := registerUser(t, mux, "a@example.com", "passworda1")
	bTok := registerUser(t, mux, "b@example.com", "passwordb1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", aTok, `{"name":"aapp","password":"pbpassword1"}`))

	// B cannot upload to or list A's hooks (404).
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/aapp/hooks/x.pb.js", bTok, "x"))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("B put to A status=%d want 404", rr.Code)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances/aapp/hooks", bTok, ""))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("B list A status=%d want 404", rr.Code)
	}
}

func TestUserAssetsDeploy(t *testing.T) {
	s, mux := newTestServer(t, &mockProv{})
	var got assets.Payload
	calls := 0
	s.pushAssets = func(_ context.Context, _ registry.Tenant, p assets.Payload) error {
		calls++
		got = p
		return nil
	}
	tok := registerUser(t, mux, "d@example.com", "passwordd1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"site","password":"pbpassword1"}`))

	index := base64.StdEncoding.EncodeToString([]byte("<!doctype html>"))
	body := `{"files":{"index.html":"` + index + `","assets/app.js":"` + base64.StdEncoding.EncodeToString([]byte("x")) + `"}}`
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/site/assets", tok, body))
	if rr.Code != http.StatusOK {
		t.Fatalf("deploy status=%d body=%s", rr.Code, rr.Body.String())
	}
	if calls != 1 || len(got.Files) != 2 {
		t.Fatalf("push not called with full set: calls=%d files=%v", calls, got.Files)
	}

	// A traversal path is rejected (400) before any push.
	calls = 0
	bad := `{"files":{"../escape":"` + index + `"}}`
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/site/assets", tok, bad))
	if rr.Code != http.StatusBadRequest || calls != 0 {
		t.Fatalf("traversal deploy status=%d calls=%d want 400/0", rr.Code, calls)
	}

	// Another user cannot deploy to this instance (404).
	other := registerUser(t, mux, "e@example.com", "passworde1")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPut, "/public/instances/site/assets", other, body))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("cross-user deploy status=%d want 404", rr.Code)
	}
}

func TestForceDelete(t *testing.T) {
	prov := &mockProv{deleteErr: errors.New("app not found")}
	_, mux := newTestServer(t, prov)
	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"orphan"}`)))

	// Without force, a Fly teardown error blocks removal (502) and the row stays.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/tenants/orphan", nil))
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("delete without force status=%d want 502", rr.Code)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/orphan", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("row should still exist, get status=%d", rr.Code)
	}

	// With force, the row is removed despite the Fly error.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/tenants/orphan?force=true", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("force delete status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/orphan", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("row should be gone, get status=%d", rr.Code)
	}
}

func TestDebugSurfacesLastError(t *testing.T) {
	prov := &mockProv{failWith: errors.New("fly boom: capacity")}
	s, mux := newTestServer(t, prov)

	// Debug OFF: provisioning failure is not surfaced on GET.
	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"boom"}`)))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/boom", nil))
	var off tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &off)
	if off.Status != registry.StatusError {
		t.Fatalf("status=%s want error", off.Status)
	}
	if off.LastError != "" {
		t.Fatalf("last_error leaked with debug off: %q", off.LastError)
	}

	// Debug ON: the stored error detail is returned.
	s.Cfg.Debug = true
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/boom", nil))
	var on tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &on)
	if !strings.Contains(on.LastError, "fly boom: capacity") {
		t.Fatalf("last_error not surfaced with debug on: %q", on.LastError)
	}
}

func TestAdminDisableEnableTenant(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	mux.ServeHTTP(httptest.NewRecorder(),
		httptest.NewRequest(http.MethodPost, "/api/tenants?wait=true", strings.NewReader(`{"name":"app1"}`)))

	// Disable.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants/app1/disable", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rr.Code, rr.Body.String())
	}
	// GET reflects disabled=true.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/app1", nil))
	var got tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if !got.Disabled {
		t.Fatalf("expected disabled=true, got %+v", got)
	}
	// Enable.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants/app1/enable", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("enable status=%d", rr.Code)
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants/app1", nil))
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got.Disabled {
		t.Fatalf("expected disabled=false after enable")
	}
	// Disable a missing tenant -> 404.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/tenants/ghost/disable", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("disable ghost status=%d want 404", rr.Code)
	}
}

func TestAdminUsersListingAndUserApps(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	aTok := registerUser(t, mux, "a@example.com", "passworda1")
	registerUser(t, mux, "b@example.com", "passwordb1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", aTok, `{"name":"aapp","password":"pbpassword1"}`))

	// List users.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/users", nil))
	var users []userResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &users)
	if len(users) != 2 {
		t.Fatalf("want 2 users, got %d", len(users))
	}
	counts := map[string]int{}
	for _, u := range users {
		counts[u.Email] = u.Instances
	}
	if counts["a@example.com"] != 1 || counts["b@example.com"] != 0 {
		t.Fatalf("instance counts wrong: %+v", counts)
	}

	// A user's apps.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/users/a@example.com/instances", nil))
	var apps []tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &apps)
	if len(apps) != 1 || apps[0].Name != "aapp" {
		t.Fatalf("user apps=%+v", apps)
	}
	// Unknown user -> 404.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/users/nobody@example.com/instances", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown user status=%d want 404", rr.Code)
	}
}

func TestDisableUserFlipsAppsAndBlocksCreate(t *testing.T) {
	_, mux := newTestServer(t, &mockProv{})
	tok := registerUser(t, mux, "u@example.com", "passwordu1")
	mux.ServeHTTP(httptest.NewRecorder(),
		userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"u1","password":"pbpassword1"}`))

	// Disable the user; their instance is flipped disabled.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/users/u@example.com/disable", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("disable-user status=%d body=%s", rr.Code, rr.Body.String())
	}
	var res map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res["instances_affected"].(float64) != 1 {
		t.Fatalf("instances_affected=%v want 1", res["instances_affected"])
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances/u1", tok, ""))
	var got tenantResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if !got.Disabled {
		t.Fatalf("instance should be disabled after user disable")
	}

	// The disabled user cannot create new instances.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodPost, "/public/instances?wait=true", tok, `{"name":"u2","password":"pbpassword1"}`))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("disabled user create status=%d want 403", rr.Code)
	}

	// Re-enable clears it.
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/users/u@example.com/enable", nil))
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, userReq(http.MethodGet, "/public/instances/u1", tok, ""))
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got.Disabled {
		t.Fatalf("instance should be enabled after user enable")
	}
}

func TestAdminAuthEnforced(t *testing.T) {
	reg, err := registry.Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() { reg.Close() })
	cfg := &config.Config{RouterMode: config.RouterModePath, SelfApp: "pbplatform", DefaultRegion: "iad", PlatformAdminToken: "s3cret"}
	s := New(reg, &mockProv{}, cfg)
	mux := s.PublicMux(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	// No token → 401.
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/tenants", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("no-token status=%d want 401", rr.Code)
	}
	// Wrong token → 401.
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/tenants", nil)
	req.Header.Set("Authorization", "Bearer nope")
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-token status=%d want 401", rr.Code)
	}
	// Correct token → 200.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/tenants", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("correct-token status=%d want 200", rr.Code)
	}
	// The ingress catch-all stays open (no token needed).
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/alice/api/health", nil))
	if rr.Code != http.StatusTeapot {
		t.Fatalf("catch-all should be open, status=%d", rr.Code)
	}
}

func TestAdminAuthFailsClosedWhenUnconfigured(t *testing.T) {
	reg, err := registry.Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open registry: %v", err)
	}
	t.Cleanup(func() { reg.Close() })
	// No PlatformAdminToken configured → admin API must be disabled, even with
	// a plausible-looking bearer token.
	cfg := &config.Config{RouterMode: config.RouterModePath, SelfApp: "pbplatform", DefaultRegion: "iad"}
	s := New(reg, &mockProv{}, cfg)
	mux := s.PublicMux(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/tenants", nil)
	req.Header.Set("Authorization", "Bearer anything")
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured admin status=%d want 503", rr.Code)
	}
	// Routing still works with the admin API disabled.
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/alice/api/health", nil))
	if rr.Code != http.StatusTeapot {
		t.Fatalf("catch-all should stay open, status=%d", rr.Code)
	}
}
