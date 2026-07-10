package registry

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestRegistryCRUD(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	if err := db.Create(ctx, Tenant{Name: "alice", App: "pb-alice", Region: "iad", Status: StatusProvisioning}); err != nil {
		t.Fatalf("create: %v", err)
	}

	// Duplicate should fail.
	if err := db.Create(ctx, Tenant{Name: "alice", App: "pb-alice"}); err == nil {
		t.Fatal("expected duplicate create to fail")
	}

	// ByName (Lookup interface) hits.
	if tn, ok := db.ByName("alice"); !ok || tn.App != "pb-alice" {
		t.Fatalf("ByName alice: %+v ok=%v", tn, ok)
	}
	if _, ok := db.ByName("nope"); ok {
		t.Fatal("ByName nope should miss")
	}

	// UpdateStatus with machine id.
	if err := db.UpdateStatus(ctx, "alice", StatusHealthy, "m-123"); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := db.Get(ctx, "alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != StatusHealthy || got.MachineID != "m-123" {
		t.Fatalf("got %+v", got)
	}

	// List.
	if err := db.Create(ctx, Tenant{Name: "bob", App: "pb-bob"}); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	list, err := db.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("want 2 tenants, got %d", len(list))
	}

	// Delete + NotFound.
	if err := db.Delete(ctx, "alice"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := db.Delete(ctx, "alice"); err != ErrNotFound {
		t.Fatalf("second delete err=%v want ErrNotFound", err)
	}
	if _, err := db.Get(ctx, "alice"); err != ErrNotFound {
		t.Fatalf("get deleted err=%v want ErrNotFound", err)
	}
}

func TestUsersTokensAndOwnership(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	u, err := db.CreateUser(ctx, "user@example.com", "hash")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if u.ID == 0 || u.InstanceLimit != DefaultInstanceLimit {
		t.Fatalf("unexpected user %+v", u)
	}
	// Duplicate email rejected.
	if _, err := db.CreateUser(ctx, "user@example.com", "hash2"); err == nil {
		t.Fatal("expected duplicate email to fail")
	}

	// Token round-trip.
	if err := db.CreateToken(ctx, "tokenhash", u.ID); err != nil {
		t.Fatalf("create token: %v", err)
	}
	got, err := db.UserByTokenHash(ctx, "tokenhash")
	if err != nil || got.ID != u.ID {
		t.Fatalf("UserByTokenHash got %+v err %v", got, err)
	}
	if _, err := db.UserByTokenHash(ctx, "bogus"); err != ErrNotFound {
		t.Fatalf("bogus token err=%v want ErrNotFound", err)
	}
	if err := db.DeleteToken(ctx, "tokenhash"); err != nil {
		t.Fatalf("delete token: %v", err)
	}
	if _, err := db.UserByTokenHash(ctx, "tokenhash"); err != ErrNotFound {
		t.Fatal("token still valid after delete")
	}

	// Ownership + quota counting.
	own := u.ID
	if err := db.Create(ctx, Tenant{Name: "a", App: "pb-a", OwnerUserID: &own}); err != nil {
		t.Fatalf("create a: %v", err)
	}
	if err := db.Create(ctx, Tenant{Name: "b", App: "pb-b", OwnerUserID: &own}); err != nil {
		t.Fatalf("create b: %v", err)
	}
	if err := db.Create(ctx, Tenant{Name: "platform", App: "pb-platform"}); err != nil { // no owner
		t.Fatalf("create platform: %v", err)
	}
	n, err := db.CountByOwner(ctx, own)
	if err != nil || n != 2 {
		t.Fatalf("CountByOwner=%d err=%v want 2", n, err)
	}
	owned, err := db.ListByOwner(ctx, own)
	if err != nil || len(owned) != 2 {
		t.Fatalf("ListByOwner len=%d err=%v want 2", len(owned), err)
	}
	// Round-trip owner pointer.
	ra, _ := db.Get(ctx, "a")
	if ra.OwnerUserID == nil || *ra.OwnerUserID != own {
		t.Fatalf("owner not persisted: %+v", ra.OwnerUserID)
	}
	rp, _ := db.Get(ctx, "platform")
	if rp.OwnerUserID != nil {
		t.Fatalf("platform tenant should have nil owner, got %v", *rp.OwnerUserID)
	}

	// Quota limit update.
	if err := db.SetUserLimit(ctx, "user@example.com", 10); err != nil {
		t.Fatalf("set limit: %v", err)
	}
	u2, _ := db.GetUserByEmail(ctx, "user@example.com")
	if u2.InstanceLimit != 10 {
		t.Fatalf("limit=%d want 10", u2.InstanceLimit)
	}
}

// TestMigrateFromPreAuthSchema reproduces the deploy failure where a registry
// created before the auth work (an old tenants table with none of the new
// columns) is opened by the current code. Open must add the columns and create
// the indexes without a "no such column: owner_user_id" error.
func TestMigrateFromPreAuthSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")

	// Seed an old-shaped database and a row, then close it.
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	_, err = old.Exec(`CREATE TABLE tenants (
		name TEXT PRIMARY KEY, app TEXT NOT NULL, machine_id TEXT NOT NULL DEFAULT '',
		region TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'provisioning',
		flycast_ip TEXT NOT NULL DEFAULT '', admin_email TEXT NOT NULL DEFAULT '',
		admin_pw TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL);`)
	if err != nil {
		t.Fatalf("create old table: %v", err)
	}
	if _, err := old.Exec(`INSERT INTO tenants (name, app, created_at) VALUES ('legacy','pb-legacy',0)`); err != nil {
		t.Fatalf("seed row: %v", err)
	}
	old.Close()

	// Opening with the current code must migrate cleanly.
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open/migrate pre-auth db: %v", err)
	}
	defer db.Close()

	// The legacy row is readable with the new columns defaulted.
	got, err := db.Get(ctx, "legacy")
	if err != nil {
		t.Fatalf("get legacy: %v", err)
	}
	if got.OwnerUserID != nil || got.Disabled {
		t.Fatalf("unexpected defaults: %+v", got)
	}
	// New columns are writable.
	if err := db.SetTenantDisabled(ctx, "legacy", true); err != nil {
		t.Fatalf("set disabled: %v", err)
	}
}

func TestHooks(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	if err := db.Create(ctx, Tenant{Name: "t", App: "pb-t"}); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	if err := db.PutHook(ctx, "t", "a.pb.js", "console.log(1)"); err != nil {
		t.Fatalf("put a: %v", err)
	}
	if err := db.PutHook(ctx, "t", "b.pb.js", "console.log(2)"); err != nil {
		t.Fatalf("put b: %v", err)
	}
	// Upsert overwrites.
	if err := db.PutHook(ctx, "t", "a.pb.js", "console.log(11)"); err != nil {
		t.Fatalf("upsert a: %v", err)
	}

	hooks, err := db.ListHooks(ctx, "t")
	if err != nil || len(hooks) != 2 || hooks["a.pb.js"] != "console.log(11)" {
		t.Fatalf("ListHooks=%v err=%v", hooks, err)
	}
	infos, err := db.ListHookInfo(ctx, "t")
	if err != nil || len(infos) != 2 || infos[0].Filename != "a.pb.js" || infos[0].Size == 0 {
		t.Fatalf("ListHookInfo=%+v err=%v", infos, err)
	}

	if err := db.DeleteHook(ctx, "t", "a.pb.js"); err != nil {
		t.Fatalf("delete a: %v", err)
	}
	if err := db.DeleteHook(ctx, "t", "a.pb.js"); err != ErrNotFound {
		t.Fatalf("re-delete err=%v want ErrNotFound", err)
	}

	// Deleting the tenant cascades to its hooks.
	if err := db.Delete(ctx, "t"); err != nil {
		t.Fatalf("delete tenant: %v", err)
	}
	hooks, _ = db.ListHooks(ctx, "t")
	if len(hooks) != 0 {
		t.Fatalf("hooks not cascaded: %v", hooks)
	}
}

func TestHookSyncedAt(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "reg.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := db.Create(ctx, Tenant{Name: "t", App: "pb-t"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, ok := db.HookSyncedAt(ctx, "t"); ok {
		t.Fatal("no sync recorded yet, want ok=false")
	}
	if err := db.SetHookSynced(ctx, "t"); err != nil {
		t.Fatalf("set synced: %v", err)
	}
	ts, ok := db.HookSyncedAt(ctx, "t")
	if !ok || ts.IsZero() {
		t.Fatalf("HookSyncedAt after set: ts=%v ok=%v", ts, ok)
	}

	// Deleting the tenant clears its sync record.
	if err := db.Delete(ctx, "t"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := db.HookSyncedAt(ctx, "t"); ok {
		t.Fatal("sync record should be removed with the tenant")
	}
}
