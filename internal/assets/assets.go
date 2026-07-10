// Package assets carries a tenant's static frontend (the files served from
// PocketBase's pb_public) between the CLIs, the control plane, and the tenant
// supervisor. It defines the wire format, the size limits, path safety, and the
// atomic on-disk write.
//
// Unlike hooks, assets are not stored in the control-plane registry: the build
// output is the source of truth, so a deploy streams straight through to the
// tenant. Re-provisioning a tenant means re-running deploy.
package assets

import (
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits bound a single deploy. They are generous for a PoC-scale SPA and keep
// the whole payload in memory on both ends; a tar stream would lift them later.
const (
	MaxFileSize = 10 << 20 // 10 MiB per file
	MaxTotal    = 50 << 20 // 50 MiB decoded per deploy
	MaxFiles    = 5000
)

// Payload is the JSON body of an asset deploy: forward-slash relative path to
// base64-encoded file content.
type Payload struct {
	Files map[string]string `json:"files"`
}

// ValidPath reports whether p is a safe destination inside pb_public: a
// normalized, relative, forward-slash path that cannot escape the directory.
func ValidPath(p string) bool {
	if p == "" || len(p) > 1024 {
		return false
	}
	if strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return false
	}
	if p != path.Clean(p) {
		return false
	}
	return p != ".." && !strings.HasPrefix(p, "../")
}

// Validate checks paths, per-file size, total size, and file count, decoding
// each entry to confirm it is valid base64.
func (p Payload) Validate() error {
	if len(p.Files) == 0 {
		return fmt.Errorf("no files")
	}
	if len(p.Files) > MaxFiles {
		return fmt.Errorf("too many files: %d (max %d)", len(p.Files), MaxFiles)
	}
	var total int
	for name, b64 := range p.Files {
		if !ValidPath(name) {
			return fmt.Errorf("invalid path: %q", name)
		}
		data, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return fmt.Errorf("decode %s: %w", name, err)
		}
		if len(data) > MaxFileSize {
			return fmt.Errorf("%s exceeds %d bytes", name, MaxFileSize)
		}
		total += len(data)
		if total > MaxTotal {
			return fmt.Errorf("deploy exceeds %d bytes total", MaxTotal)
		}
	}
	return nil
}

// Collect walks root and returns a Payload of every regular file, keyed by its
// forward-slash path relative to root. It enforces the same limits as Validate
// so oversized builds fail before any upload.
func Collect(root string) (Payload, error) {
	p := Payload{Files: map[string]string{}}
	var total int
	err := filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, fp)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !ValidPath(rel) {
			return fmt.Errorf("unsafe path %q under %s", rel, root)
		}
		data, err := os.ReadFile(fp)
		if err != nil {
			return err
		}
		if len(data) > MaxFileSize {
			return fmt.Errorf("%s exceeds %d bytes", rel, MaxFileSize)
		}
		total += len(data)
		if total > MaxTotal {
			return fmt.Errorf("deploy exceeds %d bytes total", MaxTotal)
		}
		p.Files[rel] = base64.StdEncoding.EncodeToString(data)
		return nil
	})
	if err != nil {
		return Payload{}, err
	}
	if len(p.Files) == 0 {
		return Payload{}, fmt.Errorf("no files under %s", root)
	}
	if len(p.Files) > MaxFiles {
		return Payload{}, fmt.Errorf("too many files: %d (max %d)", len(p.Files), MaxFiles)
	}
	return p, nil
}

// Write atomically replaces dir's contents with the payload. It decodes into a
// sibling temp directory and renames it into place, so a crashed or partial
// deploy never leaves a half-written frontend being served. dir and its
// siblings must be on one filesystem (they are: all under the tenant volume).
func Write(dir string, p Payload) error {
	if err := p.Validate(); err != nil {
		return err
	}
	tmp := dir + ".new"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	for name, b64 := range p.Files {
		data, _ := base64.StdEncoding.DecodeString(b64) // already validated
		full := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			return err
		}
	}
	old := dir + ".old"
	_ = os.RemoveAll(old)
	if _, err := os.Stat(dir); err == nil {
		if err := os.Rename(dir, old); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return os.RemoveAll(old)
}
