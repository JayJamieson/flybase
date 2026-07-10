// Package config parses environment configuration for the flybase ingress /
// control-plane binary and holds shared constants.
package config

import (
	"fmt"
	"os"
	"strings"
)

// Ports and paths used across the platform.
const (
	// TenantInternalPort is the port PocketBase listens on inside the tenant
	// Machine and the internal port exposed by the tenant service.
	TenantInternalPort = 8080

	// TenantServicePort is the external service port on the tenant app that
	// Flycast routes to (see MachineConfig.Services in flyclient).
	TenantServicePort = 80

	// TenantAdminPort is the internal+external port of the supervisor admin
	// listener (hook push), exposed as a second Flycast service port and
	// reachable only from the control-plane network.
	TenantAdminPort = 8091

	// TenantDataDir is where the tenant volume is mounted and PocketBase keeps
	// its data. Must match the supervisor's --dir flag.
	TenantDataDir = "/pb/pb_data"

	// AppPrefix is prepended to a tenant name to form its Fly app name.
	AppPrefix = "pb-"
)

// RouterMode selects how the ingress resolves tenants from requests.
type RouterMode string

const (
	RouterModePath      RouterMode = "path"
	RouterModeSubdomain RouterMode = "subdomain"
)

type Config struct {
	// PublicAddr is the listen address for the public ingress + control-plane
	// API (e.g. ":8080").
	PublicAddr string

	// AdminAddr is the listen address for the operator admin console. It is a
	// private, 6PN-only listener (no [http_service]/public IP maps to it), so it
	// is reachable only over the org's private network — e.g. via
	// `fly proxy 8082:8082 -a <app>`. Empty disables the console.
	AdminAddr string

	// RegistryPath is the SQLite file backing the tenant registry.
	RegistryPath string

	// FlyAPIToken authenticates flaps/Machines API calls.
	FlyAPIToken string
	// Org is the Fly organization slug that owns tenant apps.
	Org string
	// TenantImage is the container image reference used for every tenant.
	TenantImage string
	// DefaultRegion is where tenant Machines/volumes are created unless the
	// request overrides it.
	DefaultRegion string
	// SelfApp is this app's Fly app name, used as the host fallback when
	// building tenant URLs (https://<SelfApp>.fly.dev/<name>/...).
	SelfApp string

	// RouterMode is "path" (default, PoC) or "subdomain".
	RouterMode RouterMode
	// BaseDomain is the apex used by the subdomain router, e.g. "example.com".
	BaseDomain string
	// ControlPlaneHost is the dedicated host the control plane is served on in
	// subdomain mode, e.g. "api-flybase.example.com". It is a sibling of
	// BaseDomain (not covered by the *.BaseDomain wildcard), so the landing page
	// and other host-guarded platform surfaces must recognize it explicitly.
	// Empty (path mode, or subdomain mode without a dedicated API host) falls
	// back to BaseDomain / the .fly.dev host. See docs/domain-migration.md.
	ControlPlaneHost string

	// PlatformAdminToken gates the admin API (/api/...). When empty, admin auth
	// is DISABLED (dev mode) and a warning is logged at startup.
	PlatformAdminToken string

	// Debug, when true, surfaces internal error detail in API responses (e.g.
	// the last provisioning error on GET) so failures don't require reading the
	// Fly console logs.
	Debug bool

	// IsolateTenants puts each tenant on its own private network. Requires
	// FlycastNetwork set to a network the control plane can reach. Default off
	// (tenants share the org network). See docs/networking-hardening.md.
	IsolateTenants bool
	// FlycastNetwork is the network to allocate tenant Flycast IPs on. Empty
	// uses the app's default network.
	FlycastNetwork string
}

// TenantURL returns the canonical public base URL for a tenant. It is injected
// into the tenant as PB_APP_URL and used to set PocketBase's Application URL,
// which drives the links in verification/reset emails and OAuth2 redirects.
func (c *Config) TenantURL(name string) string {
	if c.RouterMode == RouterModeSubdomain {
		return fmt.Sprintf("https://%s.%s", name, c.BaseDomain)
	}
	return fmt.Sprintf("https://%s.fly.dev/%s", c.SelfApp, name)
}

// Load reads configuration from the environment, applying defaults suitable
// for the PoC. It returns an error only for values that are required to run
// the provisioner (the token/org/image); the ingress can still serve routing
// without them but provisioning will fail loudly.
func Load() (*Config, error) {
	c := &Config{
		PublicAddr:         env("PUBLIC_ADDR", ":8080"),
		AdminAddr:          env("ADMIN_ADDR", ":8082"),
		RegistryPath:       env("REGISTRY_PATH", "/data/registry.db"),
		FlyAPIToken:        os.Getenv("FLY_API_TOKEN"),
		Org:                env("FLY_ORG", "personal"),
		TenantImage:        os.Getenv("TENANT_IMAGE"),
		DefaultRegion:      env("PRIMARY_REGION", "iad"),
		SelfApp:            env("FLY_APP_NAME", "pbplatform"),
		RouterMode:         RouterMode(env("ROUTER_MODE", string(RouterModePath))),
		BaseDomain:         os.Getenv("BASE_DOMAIN"),
		ControlPlaneHost:   os.Getenv("CONTROL_PLANE_HOST"),
		PlatformAdminToken: os.Getenv("PLATFORM_ADMIN_TOKEN"),
		Debug:              os.Getenv("DEBUG") == "true" || os.Getenv("DEBUG") == "1",
		IsolateTenants:     os.Getenv("TENANT_ISOLATION") == "true" || os.Getenv("TENANT_ISOLATION") == "1",
		FlycastNetwork:     os.Getenv("FLYCAST_NETWORK"),
	}

	switch c.RouterMode {
	case RouterModePath, RouterModeSubdomain:
	default:
		return nil, fmt.Errorf("invalid ROUTER_MODE %q (want %q or %q)", c.RouterMode, RouterModePath, RouterModeSubdomain)
	}
	if c.RouterMode == RouterModeSubdomain && c.BaseDomain == "" {
		return nil, fmt.Errorf("ROUTER_MODE=subdomain requires BASE_DOMAIN")
	}
	return c, nil
}

// ProvisioningReady reports whether the fields required to talk to Fly are set.
func (c *Config) ProvisioningReady() error {
	var missing []string
	if c.FlyAPIToken == "" {
		missing = append(missing, "FLY_API_TOKEN")
	}
	if c.TenantImage == "" {
		missing = append(missing, "TENANT_IMAGE")
	}
	if c.Org == "" {
		missing = append(missing, "FLY_ORG")
	}
	if len(missing) > 0 {
		return fmt.Errorf("provisioning disabled, missing env: %s", strings.Join(missing, ", "))
	}
	return nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
