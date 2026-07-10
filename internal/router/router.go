// Package router resolves an incoming HTTP request to a target tenant and the
// path that should be forwarded to PocketBase. It has two implementations:
// PathRouter for the current path-prefix  and SubdomainRouter for the
// future custom-domain. The Router interface is the only seam that changes
// between the two.
package router

import (
	"net/http"
	"strings"

	"github.com/jayjamieson/flybase/internal/registry"
)

// Tenant is the minimal target information the proxy/replay handlers need.
type Tenant struct {
	Name      string
	App       string // fly app name, e.g. "pb-alice"
	MachineID string
	Disabled  bool
}

// Router resolves a request to a tenant plus the path to forward.
type Router interface {
	// ResolveTenant returns the target tenant and the path that should be
	// forwarded to PocketBase (prefix already stripped where applicable).
	ResolveTenant(r *http.Request) (t Tenant, forwardPath string, ok bool)
}

func toTenant(t registry.Tenant) Tenant {
	return Tenant{Name: t.Name, App: t.App, MachineID: t.MachineID, Disabled: t.Disabled}
}

// PathRouter serves https://<ingress>.fly.dev/<name>/rest... It strips the
// /<name> prefix because PocketBase has no base-path setting.
type PathRouter struct{ Reg registry.Lookup }

func (p *PathRouter) ResolveTenant(r *http.Request) (Tenant, string, bool) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	name := parts[0]
	if name == "" {
		return Tenant{}, "", false
	}
	t, ok := p.Reg.ByName(name)
	if !ok {
		return Tenant{}, "", false
	}
	fwd := "/"
	if len(parts) == 2 {
		fwd = "/" + parts[1]
	}
	return toTenant(t), fwd, true
}

// SubdomainRouter serves https://<name>.example.com/rest... The path passes
// through unchanged since each tenant lives at the root of its own subdomain.
type SubdomainRouter struct {
	Reg  registry.Lookup
	Base string // e.g. "example.com"
}

func (s *SubdomainRouter) ResolveTenant(r *http.Request) (Tenant, string, bool) {
	host := r.Host
	if i := strings.IndexByte(host, ':'); i >= 0 { // drop any :port
		host = host[:i]
	}
	suffix := "." + s.Base
	if !strings.HasSuffix(host, suffix) {
		return Tenant{}, "", false
	}
	name := strings.TrimSuffix(host, suffix)
	if name == "" || strings.Contains(name, ".") {
		return Tenant{}, "", false
	}
	t, ok := s.Reg.ByName(name)
	if !ok {
		return Tenant{}, "", false
	}
	return toTenant(t), r.URL.Path, true // no prefix to strip
}
