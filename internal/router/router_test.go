package router

import (
	"net/http/httptest"
	"testing"

	"github.com/jayjamieson/flybase/internal/registry"
)

type fakeLookup map[string]registry.Tenant

func (f fakeLookup) ByName(name string) (registry.Tenant, bool) {
	t, ok := f[name]
	return t, ok
}

func TestPathRouter(t *testing.T) {
	reg := fakeLookup{"alice": {Name: "alice", App: "pb-alice", MachineID: "m1"}}
	pr := &PathRouter{Reg: reg}

	cases := []struct {
		path    string
		wantOK  bool
		wantApp string
		wantFwd string
	}{
		{"/alice", true, "pb-alice", "/"},
		{"/alice/", true, "pb-alice", "/"},
		{"/alice/api/health", true, "pb-alice", "/api/health"},
		{"/alice/_/", true, "pb-alice", "/_/"},
		{"/bob/api", false, "", ""},
		{"/", false, "", ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", c.path, nil)
		tn, fwd, ok := pr.ResolveTenant(r)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v want %v", c.path, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if tn.App != c.wantApp || fwd != c.wantFwd {
			t.Errorf("%s: got app=%s fwd=%s want app=%s fwd=%s", c.path, tn.App, fwd, c.wantApp, c.wantFwd)
		}
	}
}

func TestSubdomainRouter(t *testing.T) {
	reg := fakeLookup{"alice": {Name: "alice", App: "pb-alice"}}
	sr := &SubdomainRouter{Reg: reg, Base: "example.com"}

	cases := []struct {
		host   string
		path   string
		wantOK bool
	}{
		{"alice.example.com", "/api/health", true},
		{"alice.example.com:443", "/", true},
		{"bob.example.com", "/", false},
		{"example.com", "/", false},
		{"a.b.example.com", "/", false}, // nested subdomain rejected
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "http://"+c.host+c.path, nil)
		r.Host = c.host
		tn, fwd, ok := sr.ResolveTenant(r)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v want %v", c.host, ok, c.wantOK)
			continue
		}
		if ok {
			if tn.App != "pb-alice" {
				t.Errorf("%s: app=%s want pb-alice", c.host, tn.App)
			}
			if fwd != c.path {
				t.Errorf("%s: fwd=%s want %s (unchanged)", c.host, fwd, c.path)
			}
		}
	}
}
