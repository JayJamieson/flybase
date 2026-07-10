package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jayjamieson/flybase/internal/router"
)

// stubRouter resolves every request to a fixed tenant.
type stubRouter struct {
	t  router.Tenant
	ok bool
}

func (s stubRouter) ResolveTenant(*http.Request) (router.Tenant, string, bool) {
	return s.t, "/", s.ok
}

func TestIngressDisabledReturns403(t *testing.T) {
	ing := NewIngress(stubRouter{t: router.Tenant{Name: "a", App: "pb-a", Disabled: true}, ok: true})
	rr := httptest.NewRecorder()
	ing.ServeHTTP(rr, httptest.NewRequest("GET", "/a/api/health", nil))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("disabled tenant status=%d want 403", rr.Code)
	}
	if rr.Body.Len() == 0 {
		t.Fatal("expected a disabled message body")
	}
}

func TestIngressUnknownReturns404(t *testing.T) {
	ing := NewIngress(stubRouter{ok: false})
	rr := httptest.NewRecorder()
	ing.ServeHTTP(rr, httptest.NewRequest("GET", "/ghost/x", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown tenant status=%d want 404", rr.Code)
	}
}

func TestReplayDisabledReturns403(t *testing.T) {
	h := NewReplay(stubRouter{t: router.Tenant{Name: "a", App: "pb-a", Disabled: true}, ok: true})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("disabled replay status=%d want 403", rr.Code)
	}
	if rr.Header().Get("fly-replay") != "" {
		t.Fatal("disabled tenant must not emit a fly-replay header")
	}
}
