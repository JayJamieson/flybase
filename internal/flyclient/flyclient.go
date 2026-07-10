// Package flyclient is a thin wrapper over fly-go's flaps (Machines API)
// client. It provisions each tenant as its own internal-only Fly app with one
// Machine, one volume, and a private Flycast IP so idle tenants can scale to
// zero and be woken on demand.
//
// Verified against github.com/superfly/fly-go v0.8.0:
//   - flaps.NewWithOptions(ctx, NewClientOpts{Tokens})       // no AppName field
//   - CreateApp(ctx, CreateAppRequest{Name, Org, Network})
//   - CreateVolume(ctx, appName, fly.CreateVolumeRequest{SizeGb *int})
//   - Launch(ctx, appName, fly.LaunchMachineInput{})
//   - Wait(ctx, appName, machineID, WithWaitStates("started"), WithWaitTimeout)
//   - DeleteApp(ctx, name)   // cascades to machines + volumes
package flyclient

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"

	"github.com/jayjamieson/flybase/internal/config"
)

type Options struct {
	Token       string // FLY_API_TOKEN
	Org         string // organization slug that owns tenant apps
	TenantImage string // container image every tenant runs
	// AppURL returns the canonical public URL for a tenant name; when set, its
	// result is injected as PB_APP_URL so the tenant can set its PocketBase
	// Application URL. Optional.
	AppURL func(name string) string

	// IsolateTenants, when true, creates each tenant app on its own private
	// network (pb-<name>-net) so tenants cannot reach each other or the control
	// plane over 6PN. Requires FlycastNetwork to be set to a network the control
	// plane can reach (see docs/networking-hardening.md). Default false.
	IsolateTenants bool

	// FlycastNetwork is the network to allocate each tenant's Flycast IP on.
	// Empty allocates on the app's default network (works when tenants and the
	// control plane share the org default network). For isolation, set this to
	// the control plane's named network. There is no network literally named
	// "default"; leave empty rather than using that.
	FlycastNetwork string
}

// Client provisions and tears down tenant apps. It uses two Fly APIs: flaps
// (api.machines.dev) for apps/volumes/machines, and GraphQL (api.fly.io) for
// IP allocation, which flaps does not expose.
type Client struct {
	flaps *flaps.Client
	gql   *fly.Client
	opts  Options

	mu    sync.Mutex
	orgID string // resolved from the org slug, cached
}

// Provisioned is the result of a successful CreateTenant.
type Provisioned struct {
	App        string
	MachineID  string
	FlycastIP  string
	AdminEmail string
	AdminPW    string
	AdminToken string // preshared token for control-plane -> supervisor pushes
}

// New builds the flaps and GraphQL clients.
func New(ctx context.Context, opts Options) (*Client, error) {
	tok := tokens.Parse(opts.Token)
	fc, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{
		Tokens:    tok,
		UserAgent: "flybase-controlplane",
	})
	if err != nil {
		return nil, fmt.Errorf("flaps client: %w", err)
	}
	// BaseURL must be set explicitly: fly-go's package default is empty unless
	// SetBaseURL is called (flyctl does; we don't), which yields a bare
	// "/graphql" URL with no host.
	graphURL := os.Getenv("FLY_API_BASE_URL")
	if graphURL == "" {
		graphURL = "https://api.fly.io"
	}
	gql := fly.NewClientFromOptions(fly.ClientOptions{
		Tokens:  tok,
		Name:    "flybase-controlplane",
		Version: "0",
		BaseURL: graphURL,
	})
	return &Client{flaps: fc, gql: gql, opts: opts}, nil
}

// organizationID resolves the org slug to its GraphQL id (cached). The id is
// required so IP allocation can scope the "default" Flycast network lookup.
func (c *Client) organizationID(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.orgID != "" {
		return c.orgID, nil
	}
	org, err := c.gql.GetOrganizationBySlug(ctx, c.opts.Org)
	if err != nil {
		return "", fmt.Errorf("resolve org %q: %w", c.opts.Org, err)
	}
	c.orgID = org.ID
	return c.orgID, nil
}

// CreateTenant provisions app -> Flycast IP -> volume -> Machine and waits for
// the Machine to reach the "started" state. It does not wait for PocketBase to
// become healthy; the caller polls /api/health for that.
//
// adminEmail/adminPW seed the PocketBase superuser: user-created instances pass
// the owner's email and a chosen password; either empty falls back to a
// generated value (admin@<name>.local / random password).
func (c *Client) CreateTenant(ctx context.Context, name, region, adminEmail, adminPW string) (Provisioned, error) {
	if region == "" {
		region = "iad"
	}
	app := config.AppPrefix + name
	if adminEmail == "" {
		adminEmail = fmt.Sprintf("admin@%s.local", name)
	}
	if adminPW == "" {
		var err error
		if adminPW, err = randomPassword(); err != nil {
			return Provisioned{}, err
		}
	}
	// Preshared token the control plane presents when pushing hooks to this
	// tenant's supervisor admin listener (used from Stage 4 onward).
	adminToken, err := randomPassword()
	if err != nil {
		return Provisioned{}, err
	}

	// Network wiring. Isolation puts each tenant on its own private network and
	// allocates its Flycast IP on a network the control plane can reach; the
	// default (non-isolated) path shares the org network so no network arg is
	// needed. A named Flycast network must be resolved within the org, so we
	// need the org id only in that case.
	tenantNetwork := ""
	if c.opts.IsolateTenants {
		tenantNetwork = app + "-net"
	}
	flycastNetwork := c.opts.FlycastNetwork
	var orgID string
	if flycastNetwork != "" {
		if orgID, err = c.organizationID(ctx); err != nil {
			return Provisioned{}, err
		}
	}

	// 1) internal-only app (no public IP is ever allocated).
	if _, err := c.flaps.CreateApp(ctx, flaps.CreateAppRequest{
		Name:    app,
		Org:     c.opts.Org,
		Network: tenantNetwork,
	}); err != nil {
		return Provisioned{}, fmt.Errorf("create app %s: %w", app, err)
	}

	// 2) Flycast (private v6) IP so Fly Proxy can wake/route a stopped Machine.
	// IP allocation is a GraphQL operation; the flaps API does not expose it.
	ip, err := c.gql.AllocateIPAddress(ctx, app, "private_v6", "", orgID, flycastNetwork)
	if err != nil {
		_ = c.flaps.DeleteApp(ctx, app) // best-effort rollback
		return Provisioned{}, fmt.Errorf("assign flycast ip: %w", err)
	}

	// 3) data volume, mounted at the PocketBase data dir.
	vol, err := c.flaps.CreateVolume(ctx, app, fly.CreateVolumeRequest{
		Name:   "pb_data",
		Region: region,
		SizeGb: fly.IntPointer(1),
	})
	if err != nil {
		_ = c.flaps.DeleteApp(ctx, app)
		return Provisioned{}, fmt.Errorf("create volume: %w", err)
	}

	// 4) launch the Machine with the tenant image + autostop=stop / autostart.
	guest := &fly.MachineGuest{MemoryMB: 256}
	if err := guest.SetSize("shared-cpu-1x"); err != nil {
		_ = c.flaps.DeleteApp(ctx, app)
		return Provisioned{}, fmt.Errorf("guest size: %w", err)
	}
	env := map[string]string{
		"INSTANCE_NAME":          name,
		"PB_ADMIN_EMAIL":         adminEmail,
		"PB_ADMIN_PASSWORD":      adminPW,
		"SUPERVISOR_ADMIN_TOKEN": adminToken,
	}
	if c.opts.AppURL != nil {
		env["PB_APP_URL"] = c.opts.AppURL(name)
	}
	cfg := &fly.MachineConfig{
		Image:  c.opts.TenantImage,
		Env:    env,
		Mounts: []fly.MachineMount{{Volume: vol.ID, Path: config.TenantDataDir}},
		Services: []fly.MachineService{
			{
				// PocketBase (browser traffic via the ingress reverse proxy).
				Protocol:     "tcp",
				InternalPort: config.TenantInternalPort,
				Autostop:     fly.Pointer(fly.MachineAutostopStop),
				Autostart:    fly.BoolPointer(true),
				Ports: []fly.MachinePort{{
					Port:     fly.IntPointer(config.TenantServicePort),
					Handlers: []string{"http"},
				}},
			},
			{
				// Supervisor admin listener (control-plane hook push). Hitting
				// this Flycast port also wakes a stopped Machine.
				Protocol:     "tcp",
				InternalPort: config.TenantAdminPort,
				Autostop:     fly.Pointer(fly.MachineAutostopStop),
				Autostart:    fly.BoolPointer(true),
				Ports: []fly.MachinePort{{
					Port:     fly.IntPointer(config.TenantAdminPort),
					Handlers: []string{"http"},
				}},
			},
		},
		Guest: guest,
	}

	m, err := c.flaps.Launch(ctx, app, fly.LaunchMachineInput{
		Region: region,
		Name:   app,
		Config: cfg,
	})
	if err != nil {
		_ = c.flaps.DeleteApp(ctx, app)
		return Provisioned{}, fmt.Errorf("launch machine: %w", err)
	}

	if err := c.flaps.Wait(ctx, app, m.ID,
		flaps.WithWaitStates("started"),
		flaps.WithWaitTimeout(90*time.Second),
	); err != nil {
		return Provisioned{App: app, MachineID: m.ID}, fmt.Errorf("wait started: %w", err)
	}

	return Provisioned{
		App:        app,
		MachineID:  m.ID,
		FlycastIP:  ip.Address,
		AdminEmail: adminEmail,
		AdminPW:    adminPW,
		AdminToken: adminToken,
	}, nil
}

// DeleteTenant destroys the tenant app, which cascades to its Machine and
// volume. It is idempotent: an already-absent app (e.g. a provision that failed
// before/after app creation) is treated as success.
func (c *Client) DeleteTenant(ctx context.Context, app string) error {
	if err := c.flaps.DeleteApp(ctx, app); err != nil {
		if errors.Is(err, flaps.ErrFlapsNotFound) {
			return nil // already gone
		}
		return fmt.Errorf("delete app %s: %w", app, err)
	}
	return nil
}

// firstMachine returns the tenant's single Machine (tenants are one-Machine by
// design).
func (c *Client) firstMachine(ctx context.Context, app string) (*fly.Machine, error) {
	machines, err := c.flaps.List(ctx, app, "")
	if err != nil {
		return nil, fmt.Errorf("list machines for %s: %w", app, err)
	}
	if len(machines) == 0 {
		return nil, fmt.Errorf("no machines for %s", app)
	}
	return machines[0], nil
}

// MachineState returns the state of the tenant's (single) Machine, e.g.
// "started", "stopped", or "" if none exist.
func (c *Client) MachineState(ctx context.Context, app string) (string, error) {
	machines, err := c.flaps.List(ctx, app, "")
	if err != nil {
		return "", fmt.Errorf("list machines for %s: %w", app, err)
	}
	if len(machines) == 0 {
		return "", nil
	}
	return machines[0].State, nil
}

func (c *Client) StartTenant(ctx context.Context, app string) error {
	m, err := c.firstMachine(ctx, app)
	if err != nil {
		return err
	}
	if _, err := c.flaps.Start(ctx, app, m.ID, ""); err != nil {
		return fmt.Errorf("start %s: %w", app, err)
	}
	return nil
}

func (c *Client) StopTenant(ctx context.Context, app string) error {
	m, err := c.firstMachine(ctx, app)
	if err != nil {
		return err
	}
	if err := c.flaps.Stop(ctx, app, fly.StopMachineInput{ID: m.ID}, ""); err != nil {
		return fmt.Errorf("stop %s: %w", app, err)
	}
	return nil
}

// RestartTenant restarts the tenant's Machine (used to apply changes that need
// a clean boot, e.g. re-running migrations after a hook sync).
func (c *Client) RestartTenant(ctx context.Context, app string) error {
	m, err := c.firstMachine(ctx, app)
	if err != nil {
		return err
	}
	if err := c.flaps.Restart(ctx, app, fly.RestartMachineInput{ID: m.ID}, ""); err != nil {
		return fmt.Errorf("restart %s: %w", app, err)
	}
	return nil
}

// TenantImage returns the container image the tenant's Machine is currently
// configured to run, read live from the Machines API.
func (c *Client) TenantImage(ctx context.Context, app string) (string, error) {
	m, err := c.firstMachine(ctx, app)
	if err != nil {
		return "", err
	}
	if m.Config == nil {
		return "", fmt.Errorf("machine %s has no config", m.ID)
	}
	return m.Config.Image, nil
}

// UpdateTenantImage updates the tenant's Machine to run image in place. It
// preserves the existing config (env, mounts, services, guest) and the volume,
// swapping only the image, then waits for the Machine to reach "started". The
// volume survives, so user data and tenant hooks persist; the supervisor
// re-seeds baked platform hooks/migrations/templates from the new image on
// boot. Updating wakes a stopped Machine (autostop returns it to sleep later).
func (c *Client) UpdateTenantImage(ctx context.Context, app, image string) (string, error) {
	m, err := c.firstMachine(ctx, app)
	if err != nil {
		return "", err
	}
	if m.Config == nil {
		return "", fmt.Errorf("machine %s has no config", m.ID)
	}
	cfg := *m.Config // copy so we don't mutate the fetched machine
	cfg.Image = image
	updated, err := c.flaps.Update(ctx, app, fly.LaunchMachineInput{
		ID:     m.ID,
		Name:   m.Name,
		Region: m.Region,
		Config: &cfg,
	}, "")
	if err != nil {
		return "", fmt.Errorf("update machine %s: %w", app, err)
	}
	if err := c.flaps.Wait(ctx, app, updated.ID,
		flaps.WithWaitStates("started"),
		flaps.WithWaitTimeout(90*time.Second),
	); err != nil {
		return updated.ID, fmt.Errorf("wait started after update %s: %w", app, err)
	}
	return updated.ID, nil
}

func randomPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
