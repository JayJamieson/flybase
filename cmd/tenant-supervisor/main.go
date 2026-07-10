// Command tenant-supervisor is the init process inside a tenant Machine. It
// seeds the PocketBase superuser non-interactively, materializes JS hooks onto
// the volume, launches the stock PocketBase binary (hooks/migrations on the
// persisted volume, hooksWatch on), and runs a token-protected admin listener
// that the control plane pushes hook and frontend-asset updates to over Flycast.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jayjamieson/flybase/internal/assets"
)

// platformPrefix marks operator-owned hook files: they are re-seeded from the
// image on boot and never removed by a tenant hook sync.
const (
	platformPrefix = "platform_"
	maxHookSize    = 256 * 1024
)

// Paths and addresses default to the tenant-image layout but are overridable
// via env so the supervisor can be exercised outside a Fly Machine.
var (
	pbBinary  = envOr("PB_BINARY", "/pb/pocketbase")
	dataDir   = envOr("PB_DATA_DIR", "/pb/pb_data")
	httpAddr  = envOr("PB_HTTP_ADDR", "0.0.0.0:8080")
	adminAddr = envOr("PB_ADMIN_ADDR", "0.0.0.0:8091")

	// Hooks, migrations, and the static frontend live on the persisted volume
	// so they survive autostop/restart and cold starts need no callout.
	hooksDir      = dataDir + "/pb_hooks"
	migrationsDir = dataDir + "/pb_migrations"
	publicDir     = dataDir + "/pb_public"

	// Operator-baked defaults, copied into the volume dirs on every boot.
	seedHooksDir      = envOr("SEED_HOOKS_DIR", "/pb/seed/pb_hooks")
	seedMigrationsDir = envOr("SEED_MIGRATIONS_DIR", "/pb/seed/pb_migrations")
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[supervisor] ")

	// Prepare the on-volume hooks/migrations/public dirs and re-seed platform files.
	must(os.MkdirAll(hooksDir, 0o755))
	must(os.MkdirAll(migrationsDir, 0o755))
	must(os.MkdirAll(publicDir, 0o755))
	seedPlatform(seedHooksDir, hooksDir)
	seedPlatform(seedMigrationsDir, migrationsDir)

	// 1) Seed the superuser non-interactively (idempotent since PB v0.23
	// removed the /_/ first-run creator). --dir must match the served dir.
	if email, pw := os.Getenv("PB_ADMIN_EMAIL"), os.Getenv("PB_ADMIN_PASSWORD"); email != "" && pw != "" {
		seed := exec.Command(pbBinary, "superuser", "upsert", email, pw, "--dir", dataDir)
		seed.Stdout, seed.Stderr = os.Stdout, os.Stderr
		if err := seed.Run(); err != nil {
			log.Printf("superuser upsert failed (continuing): %v", err)
		} else {
			log.Printf("seeded superuser %s", email)
		}
	} else {
		log.Printf("PB_ADMIN_EMAIL/PASSWORD not set, skipping superuser seed")
	}

	// 2) Start PocketBase, with hooks + migrations on the volume. hooksWatch
	// (default on, UNIX) reloads PB when the admin listener writes files.
	pb := exec.Command(pbBinary, "serve",
		"--http="+httpAddr,
		"--dir", dataDir,
		"--hooksDir", hooksDir,
		"--migrationsDir", migrationsDir,
		"--publicDir", publicDir, // static frontend, pushed via /admin/assets
		"--hooksPool", "5", // small pool for 256 MB tenants
	)
	pb.Stdout, pb.Stderr = os.Stdout, os.Stderr
	if err := pb.Start(); err != nil {
		log.Fatalf("failed to start pocketbase: %v", err)
	}
	log.Printf("pocketbase started (pid=%d) on %s", pb.Process.Pid, httpAddr)

	// Forward termination signals to PocketBase for a clean shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		s := <-sigCh
		log.Printf("received %s, forwarding to pocketbase", s)
		_ = pb.Process.Signal(s)
	}()

	// 3) Admin listener for control-plane hook and asset pushes (token-protected).
	// The tenant is network-isolated and never calls back to the control plane;
	// liveness is established by the control plane polling /api/health over
	// Flycast.
	go serveAdmin()

	if err := pb.Wait(); err != nil {
		log.Fatalf("pocketbase exited: %v", err)
	}
}

// seedPlatform copies operator-baked files from src into dst, overwriting so
// image updates win. It recurses into subdirectories, preserving their layout,
// so nested assets such as pb_hooks/views/*.html (used by $template rendering)
// are materialized onto the volume alongside the top-level *.pb.js files.
// Missing src is a no-op.
func seedPlatform(src, dst string) {
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("seed read %s: %v", rel, err)
			return nil
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			log.Printf("seed write %s: %v", rel, err)
		}
		return nil
	})
	if err != nil {
		return // no seed dir baked into the image, or walk failed
	}
}

// hooksPayload is the body of a control-plane hook push: the tenant's full set
// of (non-platform) hook files, filename -> content.
type hooksPayload struct {
	Files map[string]string `json:"files"`
}

func serveAdmin() {
	token := os.Getenv("SUPERVISOR_ADMIN_TOKEN")
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /admin/hooks", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var payload hooksPayload
		if err := json.NewDecoder(io.LimitReader(r.Body, 8*1024*1024)).Decode(&payload); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := applyHooks(payload.Files); err != nil {
			log.Printf("apply hooks: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /admin/assets", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var payload assets.Payload
		if err := json.NewDecoder(io.LimitReader(r.Body, 2*assets.MaxTotal)).Decode(&payload); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := assets.Write(publicDir, payload); err != nil {
			log.Printf("apply assets: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		log.Printf("applied %d asset file(s)", len(payload.Files))
		w.WriteHeader(http.StatusNoContent)
	})
	// Read-back of the tenant-managed file set for control-plane drift checks:
	// filename -> sha256(content) for root *.pb.js hooks and views/*.html
	// templates, excluding operator-baked platform_* files (which are re-seeded
	// from the image and not tracked in the registry). The control plane
	// compares these hashes against its stored set to detect drift.
	mux.HandleFunc("GET /admin/hooks", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		files, err := hookHashes()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
	})
	mux.HandleFunc("GET /admin/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Addr: adminAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("admin listener on %s", adminAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("admin listener error: %v", err)
	}
}

// applyHooks makes the on-disk (non-platform) tenant file set match the pushed
// set: it writes/overwrites the given files and removes any tenant-managed
// files no longer present. Managed files are root-level *.pb.js hooks and
// views/*.html templates; platform files (platform_* in either location) are
// never touched. PB's hooksWatch reloads automatically on these changes.
func applyHooks(files map[string]string) error {
	// Validate names + sizes first (reject the whole push on any bad entry).
	for name, content := range files {
		if !safeHookName(name) {
			return errors.New("invalid filename: " + name)
		}
		if len(content) > maxHookSize {
			return errors.New("file too large: " + name)
		}
	}
	// Remove tenant-managed files not in the new set. We only ever consider
	// files we recognise as tenant-owned and never platform_* files.
	for _, rel := range managedFiles() {
		if strings.HasPrefix(filepath.Base(rel), platformPrefix) {
			continue
		}
		if _, keep := files[rel]; !keep {
			_ = os.Remove(filepath.Join(hooksDir, filepath.FromSlash(rel)))
		}
	}
	// Write the new set, creating parent dirs (e.g. views/) as needed.
	for name, content := range files {
		target := filepath.Join(hooksDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			return err
		}
	}
	log.Printf("applied %d file(s)", len(files))
	return nil
}

// managedFiles lists the tenant-manageable files currently on disk as
// slash-separated relative paths: root-level *.pb.js hooks and views/*.html
// templates. Used to reconcile deletions on a sync.
func managedFiles() []string {
	var out []string
	if entries, err := os.ReadDir(hooksDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".pb.js") {
				out = append(out, e.Name())
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(hooksDir, "views")); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".html") {
				out = append(out, "views/"+e.Name())
			}
		}
	}
	return out
}

// hookHashes returns sha256 hex digests of the tenant-managed files on disk
// (the same set applyHooks reconciles: root *.pb.js + views/*.html, excluding
// platform_*). It is the instance's view of "what is actually running", which
// the control plane compares against its stored set.
func hookHashes() (map[string]string, error) {
	out := map[string]string{}
	for _, rel := range managedFiles() {
		if strings.HasPrefix(filepath.Base(rel), platformPrefix) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(hooksDir, filepath.FromSlash(rel)))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		sum := sha256.Sum256(data)
		out[rel] = hex.EncodeToString(sum[:])
	}
	return out, nil
}

// safeHookName mirrors the control-plane validation: either a bare *.pb.js
// hook or a single-level views/*.html template, with no traversal and not the
// reserved platform_ prefix (checked on the basename).
func safeHookName(name string) bool {
	if name == "" || strings.Contains(name, "..") || strings.Contains(name, "\\") {
		return false
	}
	base := name
	if i := strings.LastIndex(name, "/"); i >= 0 {
		base = name[i+1:]
	}
	if strings.HasPrefix(base, platformPrefix) {
		return false
	}
	if !strings.Contains(name, "/") {
		return strings.HasSuffix(name, ".pb.js")
	}
	return strings.HasPrefix(name, "views/") &&
		strings.Count(name, "/") == 1 &&
		strings.HasSuffix(name, ".html")
}

func must(err error) {
	if err != nil {
		log.Fatalf("fatal: %v", err)
	}
}
