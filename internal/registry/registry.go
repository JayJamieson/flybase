// Package registry is the SQLite-backed store of tenants, users, API tokens,
// and per-tenant hooks. It is the source of truth for the control plane and
// the ingress name-to-tenant lookup.
package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, CGO_ENABLED=0 friendly
)

// Status values for a tenant row.
const (
	StatusProvisioning = "provisioning"
	StatusHealthy      = "healthy"
	StatusError        = "error"
)

// DefaultInstanceLimit is the per-user instance quota.
const DefaultInstanceLimit = 5

// ErrNotFound is returned when a lookup misses.
var ErrNotFound = errors.New("not found")

// Tenant is one row of the tenants table.
type Tenant struct {
	Name        string    `json:"name"`
	App         string    `json:"app"`
	MachineID   string    `json:"machine_id"`
	Region      string    `json:"region"`
	Status      string    `json:"status"`
	FlycastIP   string    `json:"flycast_ip,omitempty"`
	AdminEmail  string    `json:"admin_email,omitempty"`
	AdminPW     string    `json:"-"` // never serialized to clients
	OwnerUserID *int64    `json:"owner_user_id,omitempty"`
	AdminToken  string    `json:"-"` // preshared token for CP->supervisor push
	LastError   string    `json:"-"` // last provisioning error (surfaced only in debug)
	Disabled    bool      `json:"disabled"`
	CreatedAt   time.Time `json:"created_at"`
}

// User is a registered end user of the public plane.
type User struct {
	ID            int64     `json:"id"`
	Email         string    `json:"email"`
	PasswordHash  string    `json:"-"`
	InstanceLimit int       `json:"instance_limit"`
	Disabled      bool      `json:"disabled"`
	CreatedAt     time.Time `json:"created_at"`
}

// Lookup is the read-only surface the ingress router depends on.
type Lookup interface {
	ByName(name string) (Tenant, bool)
}

type DB struct {
	db *sql.DB
}

// Open opens (creating if needed) the registry at path and applies the schema.
func Open(path string) (*DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(on)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite is a single writer; one connection serializes writes.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	r := &DB{db: db}
	if err := r.migrate(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *DB) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS tenants (
    name          TEXT PRIMARY KEY,
    app           TEXT NOT NULL,
    machine_id    TEXT NOT NULL DEFAULT '',
    region        TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL DEFAULT 'provisioning',
    flycast_ip    TEXT NOT NULL DEFAULT '',
    admin_email   TEXT NOT NULL DEFAULT '',
    admin_pw      TEXT NOT NULL DEFAULT '',
    owner_user_id INTEGER,
    admin_token   TEXT NOT NULL DEFAULT '',
    last_error    TEXT NOT NULL DEFAULT '',
    disabled      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS users (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    email          TEXT UNIQUE NOT NULL,
    password_hash  TEXT NOT NULL,
    instance_limit INTEGER NOT NULL DEFAULT 5,
    disabled       INTEGER NOT NULL DEFAULT 0,
    created_at     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS api_tokens (
    token_hash   TEXT PRIMARY KEY,
    user_id      INTEGER NOT NULL,
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS tenant_hooks (
    tenant     TEXT NOT NULL,
    filename   TEXT NOT NULL,
    content    TEXT NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (tenant, filename)
);
CREATE TABLE IF NOT EXISTS tenant_hook_sync (
    tenant    TEXT PRIMARY KEY,
    synced_at INTEGER NOT NULL
);`
	// Order matters: create tables, then add any columns missing on registries
	// created before the auth work, THEN create indexes. Indexes reference the
	// added columns (e.g. owner_user_id), so they must come after the column
	// adds, or a pre-existing table (where CREATE TABLE IF NOT EXISTS is a
	// no-op) fails with "no such column".
	if _, err := r.db.Exec(schema); err != nil {
		return err
	}
	for _, col := range []string{
		"ALTER TABLE tenants ADD COLUMN owner_user_id INTEGER",
		"ALTER TABLE tenants ADD COLUMN admin_token TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE tenants ADD COLUMN last_error TEXT NOT NULL DEFAULT ''",
		"ALTER TABLE tenants ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0",
		"ALTER TABLE users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0",
	} {
		if _, err := r.db.Exec(col); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	const indexes = `
CREATE INDEX IF NOT EXISTS idx_tenants_owner ON tenants(owner_user_id);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON api_tokens(user_id);`
	if _, err := r.db.Exec(indexes); err != nil {
		return err
	}
	return nil
}

func (r *DB) Close() error { return r.db.Close() }

// ---- tenants ----

const tenantCols = "name, app, machine_id, region, status, flycast_ip, admin_email, admin_pw, owner_user_id, admin_token, last_error, disabled, created_at"

// Create inserts a new tenant row. It errors if the name already exists.
func (r *DB) Create(ctx context.Context, t Tenant) error {
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO tenants (`+tenantCols+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Name, t.App, t.MachineID, t.Region, t.Status, t.FlycastIP, t.AdminEmail, t.AdminPW,
		nullInt(t.OwnerUserID), t.AdminToken, t.LastError, boolInt(t.Disabled), t.CreatedAt.Unix())
	return err
}

func (r *DB) Get(ctx context.Context, name string) (Tenant, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+tenantCols+` FROM tenants WHERE name = ?`, name)
	return scanTenant(row)
}

// ByName satisfies Lookup for the ingress hot path.
func (r *DB) ByName(name string) (Tenant, bool) {
	t, err := r.Get(context.Background(), name)
	if err != nil {
		return Tenant{}, false
	}
	return t, true
}

// List returns all tenants ordered by creation time.
func (r *DB) List(ctx context.Context) ([]Tenant, error) {
	return r.queryTenants(ctx, `SELECT `+tenantCols+` FROM tenants ORDER BY created_at ASC`)
}

func (r *DB) ListByOwner(ctx context.Context, userID int64) ([]Tenant, error) {
	return r.queryTenants(ctx, `SELECT `+tenantCols+` FROM tenants WHERE owner_user_id = ? ORDER BY created_at ASC`, userID)
}

// CountByOwner returns how many tenants a user owns (for quota checks).
func (r *DB) CountByOwner(ctx context.Context, userID int64) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tenants WHERE owner_user_id = ?`, userID).Scan(&n)
	return n, err
}

func (r *DB) queryTenants(ctx context.Context, q string, args ...any) ([]Tenant, error) {
	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UpdateStatus sets the status (and optionally the machine id) of a tenant.
// Pass an empty machineID to leave it unchanged.
func (r *DB) UpdateStatus(ctx context.Context, name, status, machineID string) error {
	var (
		res sql.Result
		err error
	)
	// A successful status transition clears any prior error detail.
	if machineID != "" {
		res, err = r.db.ExecContext(ctx,
			`UPDATE tenants SET status = ?, machine_id = ?, last_error = '' WHERE name = ?`, status, machineID, name)
	} else {
		res, err = r.db.ExecContext(ctx, `UPDATE tenants SET status = ?, last_error = '' WHERE name = ?`, status, name)
	}
	if err != nil {
		return err
	}
	return affected(res)
}

// SetError marks a tenant as failed and records the error detail (surfaced in
// API responses only when the control plane runs in debug mode).
func (r *DB) SetError(ctx context.Context, name, msg string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tenants SET status = ?, last_error = ? WHERE name = ?`, StatusError, msg, name)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetProvisioned records the results of a successful flaps provision on an
// existing row, in place (no delete/re-create gap for concurrent readers).
func (r *DB) SetProvisioned(ctx context.Context, name, machineID, flycastIP, adminEmail, adminPW, adminToken string) error {
	res, err := r.db.ExecContext(ctx,
		`UPDATE tenants SET machine_id = ?, flycast_ip = ?, admin_email = ?, admin_pw = ?, admin_token = ? WHERE name = ?`,
		machineID, flycastIP, adminEmail, adminPW, adminToken, name)
	if err != nil {
		return err
	}
	return affected(res)
}

// Delete removes a tenant row and its hooks.
func (r *DB) Delete(ctx context.Context, name string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM tenants WHERE name = ?`, name)
	if err != nil {
		return err
	}
	_, _ = r.db.ExecContext(ctx, `DELETE FROM tenant_hooks WHERE tenant = ?`, name)
	_, _ = r.db.ExecContext(ctx, `DELETE FROM tenant_hook_sync WHERE tenant = ?`, name)
	return affected(res)
}

// ---- hooks ----

// HookInfo describes a stored hook file without its (potentially large) body.
type HookInfo struct {
	Filename  string    `json:"filename"`
	Size      int       `json:"size"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PutHook upserts a hook file's content for a tenant.
func (r *DB) PutHook(ctx context.Context, tenant, filename, content string) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO tenant_hooks (tenant, filename, content, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(tenant, filename) DO UPDATE SET content = excluded.content, updated_at = excluded.updated_at`,
		tenant, filename, content, time.Now().UTC().Unix())
	return err
}

func (r *DB) DeleteHook(ctx context.Context, tenant, filename string) error {
	res, err := r.db.ExecContext(ctx, `DELETE FROM tenant_hooks WHERE tenant = ? AND filename = ?`, tenant, filename)
	if err != nil {
		return err
	}
	return affected(res)
}

// ListHooks returns the tenant's full hook set as filename -> content (used to
// push the set to the tenant supervisor).
func (r *DB) ListHooks(ctx context.Context, tenant string) (map[string]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT filename, content FROM tenant_hooks WHERE tenant = ?`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var f, c string
		if err := rows.Scan(&f, &c); err != nil {
			return nil, err
		}
		out[f] = c
	}
	return out, rows.Err()
}

// ListHookInfo returns metadata (no content) for a tenant's hooks.
func (r *DB) ListHookInfo(ctx context.Context, tenant string) ([]HookInfo, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT filename, LENGTH(content), updated_at FROM tenant_hooks WHERE tenant = ? ORDER BY filename ASC`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HookInfo
	for rows.Next() {
		var (
			h  HookInfo
			ts int64
		)
		if err := rows.Scan(&h.Filename, &h.Size, &ts); err != nil {
			return nil, err
		}
		h.UpdatedAt = time.Unix(ts, 0).UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

// SetHookSynced records that the tenant's stored hook set was pushed to its
// instance at now. It is the reference point the console uses to show "last
// synced" and to reason about drift.
func (r *DB) SetHookSynced(ctx context.Context, tenant string) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO tenant_hook_sync (tenant, synced_at) VALUES (?, ?)
		 ON CONFLICT(tenant) DO UPDATE SET synced_at = excluded.synced_at`,
		tenant, time.Now().UTC().Unix())
	return err
}

// HookSyncedAt returns the last hook-sync time for a tenant and whether one has
// ever been recorded.
func (r *DB) HookSyncedAt(ctx context.Context, tenant string) (time.Time, bool) {
	var ts int64
	err := r.db.QueryRowContext(ctx, `SELECT synced_at FROM tenant_hook_sync WHERE tenant = ?`, tenant).Scan(&ts)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(ts, 0).UTC(), true
}

// ---- users ----

// CreateUser inserts a new user and returns it with its assigned id.
func (r *DB) CreateUser(ctx context.Context, email, passwordHash string) (User, error) {
	now := time.Now().UTC()
	res, err := r.db.ExecContext(ctx,
		`INSERT INTO users (email, password_hash, instance_limit, created_at) VALUES (?, ?, ?, ?)`,
		email, passwordHash, DefaultInstanceLimit, now.Unix())
	if err != nil {
		return User{}, err
	}
	id, _ := res.LastInsertId()
	return User{ID: id, Email: email, PasswordHash: passwordHash, InstanceLimit: DefaultInstanceLimit, CreatedAt: now}, nil
}

const userCols = "id, email, password_hash, instance_limit, disabled, created_at"

func (r *DB) GetUserByEmail(ctx context.Context, email string) (User, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE email = ?`, email)
	return scanUser(row)
}

func (r *DB) GetUserByID(ctx context.Context, id int64) (User, error) {
	row := r.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id)
	return scanUser(row)
}

func (r *DB) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (r *DB) SetUserLimit(ctx context.Context, email string, limit int) error {
	res, err := r.db.ExecContext(ctx, `UPDATE users SET instance_limit = ? WHERE email = ?`, limit, email)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetTenantDisabled toggles a single tenant's disabled flag. A disabled tenant
// is refused at the ingress and cannot be woken by browser traffic.
func (r *DB) SetTenantDisabled(ctx context.Context, name string, disabled bool) error {
	res, err := r.db.ExecContext(ctx, `UPDATE tenants SET disabled = ? WHERE name = ?`, boolInt(disabled), name)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetUserDisabled toggles a user's disabled flag and flips the disabled flag on
// all of that user's tenants. It returns the number of tenants affected.
func (r *DB) SetUserDisabled(ctx context.Context, userID int64, disabled bool) (int64, error) {
	if _, err := r.db.ExecContext(ctx, `UPDATE users SET disabled = ? WHERE id = ?`, boolInt(disabled), userID); err != nil {
		return 0, err
	}
	res, err := r.db.ExecContext(ctx, `UPDATE tenants SET disabled = ? WHERE owner_user_id = ?`, boolInt(disabled), userID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ---- api tokens ----

// CreateToken stores a token hash for a user.
func (r *DB) CreateToken(ctx context.Context, tokenHash string, userID int64) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO api_tokens (token_hash, user_id, created_at) VALUES (?, ?, ?)`,
		tokenHash, userID, time.Now().UTC().Unix())
	return err
}

// UserByTokenHash resolves a token hash to its user, updating last_used_at.
func (r *DB) UserByTokenHash(ctx context.Context, tokenHash string) (User, error) {
	row := r.db.QueryRowContext(ctx,
		`SELECT u.id, u.email, u.password_hash, u.instance_limit, u.disabled, u.created_at
		 FROM api_tokens t JOIN users u ON u.id = t.user_id WHERE t.token_hash = ?`, tokenHash)
	u, err := scanUser(row)
	if err != nil {
		return User{}, err
	}
	_, _ = r.db.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE token_hash = ?`,
		time.Now().UTC().Unix(), tokenHash)
	return u, nil
}

func (r *DB) DeleteToken(ctx context.Context, tokenHash string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM api_tokens WHERE token_hash = ?`, tokenHash)
	return err
}

// ---- helpers ----

func affected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanTenant(s scanner) (Tenant, error) {
	var (
		t        Tenant
		owner    sql.NullInt64
		disabled int
		ts       int64
	)
	err := s.Scan(&t.Name, &t.App, &t.MachineID, &t.Region, &t.Status, &t.FlycastIP,
		&t.AdminEmail, &t.AdminPW, &owner, &t.AdminToken, &t.LastError, &disabled, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, err
	}
	if owner.Valid {
		t.OwnerUserID = &owner.Int64
	}
	t.Disabled = disabled != 0
	t.CreatedAt = time.Unix(ts, 0).UTC()
	return t, nil
}

func scanUser(s scanner) (User, error) {
	var (
		u        User
		disabled int
		ts       int64
	)
	err := s.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.InstanceLimit, &disabled, &ts)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.Disabled = disabled != 0
	u.CreatedAt = time.Unix(ts, 0).UTC()
	return u, nil
}

func nullInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
