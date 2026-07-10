// Command ingress is the combined control-plane + ingress binary. It serves:
//   - a public listener (PUBLIC_ADDR) with the control-plane API under /api/...
//     and a tenant catch-all handled by the ingress router/proxy;
//   - a private admin-console listener (ADMIN_ADDR) with the operator web UI,
//     reachable only over the org's 6PN (e.g. via `fly proxy`), never mapped to
//     a public port.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jayjamieson/flybase/internal/config"
	"github.com/jayjamieson/flybase/internal/controlplane"
	"github.com/jayjamieson/flybase/internal/flyclient"
	"github.com/jayjamieson/flybase/internal/proxy"
	"github.com/jayjamieson/flybase/internal/registry"
	"github.com/jayjamieson/flybase/internal/router"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[ingress] ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	reg, err := registry.Open(cfg.RegistryPath)
	if err != nil {
		log.Fatalf("registry: %v", err)
	}
	defer reg.Close()

	if cfg.PlatformAdminToken == "" {
		log.Printf("WARNING: PLATFORM_ADMIN_TOKEN is unset. The admin API is disabled (fail-closed); " +
			"tenant routing still works. Set the secret to enable provisioning and management.")
	}

	// Provisioning is optional: without Fly credentials the ingress still
	// routes existing tenants and serves list/get.
	var prov controlplane.Provisioner
	if err := cfg.ProvisioningReady(); err != nil {
		log.Printf("warning: %v (create/delete will be rejected)", err)
	} else {
		fc, err := flyclient.New(context.Background(), flyclient.Options{
			Token:          cfg.FlyAPIToken,
			Org:            cfg.Org,
			TenantImage:    cfg.TenantImage,
			AppURL:         cfg.TenantURL,
			IsolateTenants: cfg.IsolateTenants,
			FlycastNetwork: cfg.FlycastNetwork,
		})
		if err != nil {
			log.Fatalf("flyclient: %v", err)
		}
		prov = fc
	}

	// Select the ingress data-plane handler based on router mode.
	var ingress http.Handler
	switch cfg.RouterMode {
	case config.RouterModeSubdomain:
		rt := &router.SubdomainRouter{Reg: reg, Base: cfg.BaseDomain}
		// Reverse-proxy over <app>.flycast, exactly like path mode (the
		// subdomain router leaves the path unchanged, which the proxy forwards
		// as-is). fly-replay is NOT used for tenant traffic: it is
		// unauthenticated and honored org-wide (a tenant-to-tenant escape) and
		// caps bodies at 1 MB. See docs/networking-hardening.md and proxy.Replay.
		ingress = proxy.NewIngress(rt)
		log.Printf("router: subdomain mode (base=%s), reverse-proxying over .flycast", cfg.BaseDomain)
	default:
		rt := &router.PathRouter{Reg: reg}
		ingress = proxy.NewIngress(rt)
		log.Printf("router: path mode, reverse-proxying over .flycast")
	}

	srv := controlplane.New(reg, prov, cfg)

	// A single public listener serves the control-plane API and the tenant
	// ingress. There is no internal listener: tenants are network-isolated and
	// never call back. Liveness comes from the Flycast health poll and hook
	// updates are pushed from control plane to tenant.
	public := &http.Server{
		Addr:              cfg.PublicAddr,
		Handler:           srv.PublicMux(ingress),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("public listener on %s", cfg.PublicAddr)
		if err := public.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// Private operator admin console. This port is NOT declared as a Fly service
	// in deploy/ingress/fly.toml, so it is never mapped to a public IP; it is
	// reachable only over the org's private network — `fly proxy 8082:8082 -a
	// <app>` then http://localhost:8082. Skipped if ADMIN_ADDR is empty or
	// templates fail to parse.
	var admin *http.Server
	if cfg.AdminAddr != "" {
		if h := srv.ConsoleMux(); h != nil {
			admin = &http.Server{
				Addr:              cfg.AdminAddr,
				Handler:           h,
				ReadHeaderTimeout: 10 * time.Second,
			}
			go func() {
				log.Printf("admin console listener on %s (private; reach via `fly proxy %s:%s -a %s`)",
					cfg.AdminAddr, port(cfg.AdminAddr), port(cfg.AdminAddr), cfg.SelfApp)
				if err := admin.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- err
				}
			}()
		}
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		log.Fatalf("server error: %v", err)
	case sig := <-stop:
		log.Printf("received %s, shutting down", sig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = public.Shutdown(ctx)
	if admin != nil {
		_ = admin.Shutdown(ctx)
	}
}

// port extracts the port from a listen address like ":8082" or "0.0.0.0:8082"
// for the human-facing `fly proxy` hint. Falls back to the whole string.
func port(addr string) string {
	if i := strings.LastIndexByte(addr, ':'); i >= 0 {
		return addr[i+1:]
	}
	return addr
}
