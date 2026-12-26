package store

import (
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnsafeRefConfinement(t *testing.T) {
	top := t.TempDir()
	sprites := filepath.Join(top, "sprites")
	if err := os.MkdirAll(sprites, 0o755); err != nil {
		t.Fatal(err)
	}
	dirs := []string{top, sprites}

	if unsafeRef("a.png", dirs, top) {
		t.Error("normal pack reference marked unsafe")
	}
	for _, value := range []string{
		"../x.png",
		"a/../../x.png",
		"/etc/x.png",
		`a\..\x.png`,
		`C:/x.png`,
		".",
	} {
		if !unsafeRef(value, dirs, top) {
			t.Errorf("%q should be unsafe", value)
		}
	}

	// A base directory that is a same-prefix sibling of top resolves outside
	// even without a ".." segment in the value.
	base := t.TempDir()
	app := filepath.Join(base, "app")
	appEvil := filepath.Join(base, "app-evil")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(appEvil, 0o755); err != nil {
		t.Fatal(err)
	}
	if !unsafeRef("x.png", []string{appEvil}, app) {
		t.Error("same-prefix sibling base directory accepted")
	}

	// A symlinked directory resolving outside top is refused.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(top, "link")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if !unsafeRef("link/x.png", dirs, top) {
		t.Error("external symlink reference accepted")
	}
}

func TestReferencedImagesSkipsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	png := color.NRGBA{R: 1, G: 2, B: 3, A: 255}
	writeGeoPNG(t, filepath.Join(root, "ok.png"), 2, 2, png)
	writeGeoPNG(t, filepath.Join(outside, "evil.png"), 2, 2, png)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	got := referencedImages(root, [][2]string{
		{"good", "ok.png"},
		{"evil", "link/evil.png"},
	}, "")
	if len(got) != 1 || got[0].rel != "ok.png" {
		t.Fatalf("referenced images = %#v, want only ok.png", got)
	}
}

func TestRemoveTreeKeepsDistinctRejectionMessages(t *testing.T) {
	s, _, outside := newLinksFixture(t)

	err := s.removeTree(filepath.Join(outside, "1"))
	if err == nil || !strings.Contains(err.Error(), "outside the data directory") {
		t.Fatalf("outside removal error = %v, want outside-root message", err)
	}

	err = s.removeTree(s.data)
	if err == nil || !strings.Contains(err.Error(), "data directory itself") {
		t.Fatalf("root removal error = %v, want root-equality message", err)
	}
}
