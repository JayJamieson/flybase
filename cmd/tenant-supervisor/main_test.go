package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestSafeHookName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"one.pb.js", true},
		{"views/page.html", true},
		{"", false},
		{"platform_x.pb.js", false},      // reserved prefix (hook)
		{"views/platform_x.html", false}, // reserved prefix (template)
		{"views/sub/x.html", false},      // nested dir
		{"views/../evil.html", false},    // traversal
		{"..\\evil.pb.js", false},        // backslash + traversal
		{"nope.txt", false},              // wrong extension
		{"views/x.txt", false},           // wrong extension under views
		{"x.html", false},                // html must live under views/
	}
	for _, c := range cases {
		if got := safeHookName(c.name); got != c.want {
			t.Errorf("safeHookName(%q)=%v want %v", c.name, got, c.want)
		}
	}
}

func TestApplyHooksReconcilesViewsAndProtectsPlatform(t *testing.T) {
	dir := t.TempDir()
	hooksDir = dir // override package var for the test
	must(os.MkdirAll(filepath.Join(dir, "views"), 0o755))

	// Seed a mix of platform and tenant files across both locations.
	seed := map[string]string{
		"platform_seed.pb.js":        "// platform hook",
		"one.pb.js":                  "// tenant hook (will be dropped)",
		"views/platform_layout.html": "platform layout",
		"views/old.html":             "tenant template (will be dropped)",
	}
	for name, content := range seed {
		p := filepath.Join(dir, filepath.FromSlash(name))
		must(os.MkdirAll(filepath.Dir(p), 0o755))
		must(os.WriteFile(p, []byte(content), 0o644))
	}

	// New tenant set: a different hook and a new template.
	if err := applyHooks(map[string]string{
		"two.pb.js":      "// new tenant hook",
		"views/new.html": "<p>new</p>",
	}); err != nil {
		t.Fatalf("applyHooks: %v", err)
	}

	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		return err == nil
	}
	// Platform files survive.
	if !exists("platform_seed.pb.js") || !exists("views/platform_layout.html") {
		t.Error("platform files must not be removed by a tenant sync")
	}
	// New tenant files written.
	if !exists("two.pb.js") || !exists("views/new.html") {
		t.Error("new tenant files should be written")
	}
	// Old tenant files removed.
	if exists("one.pb.js") || exists("views/old.html") {
		t.Error("tenant files absent from the new set should be removed")
	}
}

func TestHookHashesExcludesPlatform(t *testing.T) {
	dir := t.TempDir()
	hooksDir = dir
	must(os.MkdirAll(filepath.Join(dir, "views"), 0o755))
	files := map[string]string{
		"platform_seed.pb.js":        "// platform",
		"app.pb.js":                  "// tenant hook",
		"views/platform_layout.html": "layout",
		"views/page.html":            "<p>hi</p>",
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		must(os.MkdirAll(filepath.Dir(p), 0o755))
		must(os.WriteFile(p, []byte(content), 0o644))
	}

	got, err := hookHashes()
	if err != nil {
		t.Fatalf("hookHashes: %v", err)
	}
	// Only the two non-platform files, with correct digests.
	if len(got) != 2 {
		t.Fatalf("want 2 managed files, got %d: %v", len(got), got)
	}
	wantHook := sha256.Sum256([]byte("// tenant hook"))
	if got["app.pb.js"] != hex.EncodeToString(wantHook[:]) {
		t.Errorf("app.pb.js hash mismatch")
	}
	if _, ok := got["views/page.html"]; !ok {
		t.Error("views/page.html should be present")
	}
	if _, ok := got["platform_seed.pb.js"]; ok {
		t.Error("platform files must be excluded from hook hashes")
	}
}
