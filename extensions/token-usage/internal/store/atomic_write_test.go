package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteAtomicPersistsPrivateJSON pins the shared atomic write helper: the
// parent directory is 0700, usage.json is 0600, the JSON round-trips, and no
// temporary file remains.
func TestWriteAtomicPersistsPrivateJSON(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private", "data")
	path := filepath.Join(dir, fileName)
	payload := []byte(`{"format":1}`)

	if err := writeAtomic(path, payload); err != nil {
		t.Fatal(err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("directory mode = %o, want 0700", got)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("file mode = %o, want 0600", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("persisted file is not valid JSON: %v: %s", err, data)
	}
	if got["format"] != float64(1) {
		t.Fatalf("JSON did not round-trip: %s", data)
	}

	assertNoAtomicTempFiles(t, dir)
}

// TestWriteAtomicReadOnlyDirPreservesFile pins the failure path: a read-only
// directory returns an error, keeps the previous file byte-for-byte, and leaves
// no temporary file behind.
func TestWriteAtomicReadOnlyDirPreservesFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission bits")
	}

	dir := filepath.Join(t.TempDir(), "private", "data")
	path := filepath.Join(dir, fileName)
	original := []byte(`{"format":1}`)
	if err := writeAtomic(path, original); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if err := writeAtomic(path, []byte(`{"format":2}`)); err == nil {
		t.Fatal("expected the write to fail in a read-only directory")
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(original) {
		t.Fatalf("existing file changed after a failed write")
	}
	assertNoAtomicTempFiles(t, dir)
}

// assertNoAtomicTempFiles fails when the directory holds a leftover temporary
// file from the shared writer or the legacy usage.json.*.tmp pattern.
func assertNoAtomicTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.Contains(name, ".tmp") {
			t.Fatalf("temporary file left behind in %s: %s", dir, name)
		}
	}
}
