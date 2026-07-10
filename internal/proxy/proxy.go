// Package proxy contains the ingress data-plane handlers. Tenant traffic (both
// path-prefix and subdomain modes) goes through Ingress, a streaming reverse
// proxy over Flycast. Replay is a fly-replay handler kept for trusted
// control-plane routing only (see its doc); it is not used for tenant traffic.
// Both resolve the target tenant through a router.Router.
package proxy

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"

	"github.com/jayjamieson/flybase/internal/config"
	"github.com/jayjamieson/flybase/internal/router"
)

type ctxKey int

const targetKey ctxKey = iota

// resolved carries the routing decision from ServeHTTP into the proxy Director.
type resolved struct {
	tenant  router.Tenant
	forward string
}

// Ingress is the path- reverse-proxy handler. It forwards requests to a
// tenant's PocketBase over the Fly private network via <app>.flycast, which
// wakes a stopped Machine through Fly Proxy.
type Ingress struct {
	Router router.Router
	proxy  *httputil.ReverseProxy
}

// NewIngress builds an Ingress with a shared, streaming reverse proxy.
func NewIngress(rt router.Router) *Ingress {
	ing := &Ingress{Router: rt}
	ing.proxy = &httputil.ReverseProxy{
		// FlushInterval -1 streams responses immediately, which is required
		// for PocketBase realtime (SSE) and for streaming large uploads.
		FlushInterval: -1,
		Director:      ing.director,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("ingress: proxy error for %s: %v", r.URL.Path, err)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
	return ing
}

func (h *Ingress) director(req *http.Request) {
	res, _ := req.Context().Value(targetKey).(*resolved)
	if res == nil {
		return
	}
	// Flycast routes over the private network through Fly Proxy on the tenant
	// service port, waking a stopped Machine on demand.
	req.URL.Scheme = "http"
	req.URL.Host = fmt.Sprintf("%s.flycast:%d", res.tenant.App, config.TenantServicePort)
	req.URL.Path = res.forward // prefix stripped by the router
	req.Host = req.URL.Host
	// Preserve the original client-facing scheme/host so PocketBase builds
	// correct absolute URLs and cookies.
	if req.Header.Get("X-Forwarded-Proto") == "" {
		req.Header.Set("X-Forwarded-Proto", "https")
	}
}

func (h *Ingress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, fwd, ok := h.Router.ResolveTenant(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if t.Disabled {
		writeDisabled(w)
		return
	}
	ctx := context.WithValue(r.Context(), targetKey, &resolved{tenant: t, forward: fwd})
	h.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// writeDisabled is the response for a disabled tenant. 403 with a clear message
// so a browser or SDK client sees why access is refused, without waking the
// stopped Machine.
func writeDisabled(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte("This instance has been disabled by the administrator.\n"))
}

// Replay offloads a request to Fly Proxy with a fly-replay header, removing the
// ingress from the data path after the initial bounce (bodies <= 1 MB only).
//
// NOT for untrusted tenants: fly-replay is unauthenticated and honored by Fly
// Proxy regardless of the ingress, so any app in the org can steer requests to
// any other, which reopens the tenant-to-tenant path the network isolation
// closes. Use the reverse proxy (Ingress) for tenant traffic and keep this for
// trusted control-plane routing only. See docs/routing.md.
type Replay struct {
	Router router.Router
}

func NewReplay(rt router.Router) *Replay { return &Replay{Router: rt} }

func (h *Replay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, _, ok := h.Router.ResolveTenant(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if t.Disabled {
		writeDisabled(w)
		return
	}
	// Classic header form: the request path is forwarded unchanged, which is
	// correct because the subdomain router leaves the path at "/".
	w.Header().Set("fly-replay", "app="+t.App)
	// Any non-2xx body is discarded by Fly Proxy before replay.
	w.WriteHeader(http.StatusConflict)
}
