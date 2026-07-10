package assets

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestValidPath(t *testing.T) {
	good := []string{"index.html", "assets/app.js", "img/logo.png", "a/b/c/d.css", ".well-known/x"}
	for _, p := range good {
		if !ValidPath(p) {
			t.Errorf("ValidPath(%q) = false, want true", p)
		}
	}
	bad := []string{
		"", "/etc/passwd", "../x", "a/../../b", "..", "a/..",
		"./x", "a//b", "a/", `a\b`, "a/../b",
	}
	for _, p := range bad {
		if ValidPath(p) {
			t.Errorf("ValidPath(%q) = true, want false", p)
		}
	}
}

func TestCollectAndWriteRoundTrip(t *testing.T) {
	src := t.TempDir()
	files := map[string]string{
		"index.html":    "<!doctype html><body>hi</body>",
		"assets/app.js": "console.log(1)",
		"img/logo.png":  "\x89PNG\x00binary\xff",
	}
	for name, content := range files {
		full := filepath.Join(src, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	p, err := Collect(src)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(p.Files) != len(files) {
		t.Fatalf("Collect got %d files, want %d", len(p.Files), len(files))
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	dst := filepath.Join(t.TempDir(), "pb_public")
	if err := Write(dst, p); err != nil {
		t.Fatalf("Write: %v", err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("read %s: %v", name, err)
			continue
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestWriteReplacesPreviousContents(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "pb_public")
	first := Payload{Files: map[string]string{
		"old.html": base64.StdEncoding.EncodeToString([]byte("old")),
		"keep.js":  base64.StdEncoding.EncodeToString([]byte("v1")),
	}}
	if err := Write(dst, first); err != nil {
		t.Fatal(err)
	}
	second := Payload{Files: map[string]string{
		"keep.js": base64.StdEncoding.EncodeToString([]byte("v2")),
	}}
	if err := Write(dst, second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "old.html")); !os.IsNotExist(err) {
		t.Errorf("old.html should have been removed by the second deploy")
	}
	got, err := os.ReadFile(filepath.Join(dst, "keep.js"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2" {
		t.Errorf("keep.js = %q, want v2", got)
	}
}

func TestValidateRejectsTraversalAndBadBase64(t *testing.T) {
	if err := (Payload{Files: map[string]string{"../escape": "aGk="}}).Validate(); err == nil {
		t.Error("expected traversal path to be rejected")
	}
	if err := (Payload{Files: map[string]string{"ok.txt": "not base64!!"}}).Validate(); err == nil {
		t.Error("expected bad base64 to be rejected")
	}
	if err := (Payload{Files: map[string]string{}}).Validate(); err == nil {
		t.Error("expected empty payload to be rejected")
	}
}
