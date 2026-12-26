package httpguard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// tempGuardFindRepoRoot walks up from the test working directory (the
// tools/httpguard package directory) until it finds the repository root. It
// deliberately uses os.Getwd instead of runtime.Caller so the test stays
// green under -trimpath.
func tempGuardFindRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "extensions")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "tools", "httpguard")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repository root from %q", wd)
		}
		dir = parent
	}
}

// TestExtensionsNoNewInsecureTemp scans the real extensions/ tree and enforces
// the shrink-only baseline. Set UPDATE_TEMPGUARD_BASELINE=1 to regenerate it.
func TestExtensionsNoNewInsecureTemp(t *testing.T) {
	repoRoot := tempGuardFindRepoRoot(t)
	findings, checked, err := ScanTempGuardExtensionsDir(repoRoot)
	if err != nil {
		t.Fatalf("ScanTempGuardExtensionsDir: %v", err)
	}
	if checked == 0 {
		t.Fatal("no Go files under extensions/ were checked")
	}

	var baseline Baseline
	if os.Getenv("UPDATE_TEMPGUARD_BASELINE") == "1" {
		actual := CountByFile(findings)
		baseline = Baseline{Description: tempGuardBaselineDescription, Files: actual}
		if prev, ok := tempGuardLoadBaselineAtBase(t, repoRoot); ok {
			for file, got := range actual {
				if got > prev.Files[file] {
					t.Fatalf("refusing to raise baseline for %s (%d -> %d)", file, prev.Files[file], got)
				}
			}
			baseline.Description = prev.Description
		}
		raw, err := json.MarshalIndent(baseline, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(TempGuardBaselineFilename, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		baseline, err = LoadBaseline(TempGuardBaselineFilename)
		if err != nil {
			t.Fatalf("LoadBaseline: %v", err)
		}
	}

	t.Logf("checked %d non-test Go files under extensions/: %d insecure temporary-file finding(s) across %d file(s)",
		checked, len(findings), len(CountByFile(findings)))

	if prev, ok := tempGuardLoadBaselineAtBase(t, repoRoot); ok {
		for _, problem := range EvaluateBaselineDelta(prev.Files, baseline.Files) {
			t.Error(problem)
		}
	}
	for _, problem := range tempGuardEvaluateBaseline(findings, baseline.Files) {
		t.Error(problem)
	}
}

// tempGuardLoadBaselineAtBase reads the baseline as it exists at a base ref.
// CI_BASE_SHA is preferred; upstream/main is the local fallback. A missing
// file means this is the introducing PR.
func tempGuardLoadBaselineAtBase(t *testing.T, repoRoot string) (Baseline, bool) {
	t.Helper()
	var refs []string
	if sha := strings.TrimSpace(os.Getenv("CI_BASE_SHA")); sha != "" {
		refs = append(refs, sha)
	}
	if ref := strings.TrimSpace(os.Getenv("BASE_REF")); ref != "" {
		refs = append(refs, ref)
	}
	refs = append(refs, "upstream/main", "origin/main")

	rel := "tools/httpguard/" + TempGuardBaselineFilename
	for _, ref := range refs {
		out, err := exec.Command("git", "-C", repoRoot, "show", ref+":"+rel).Output()
		if err != nil {
			continue
		}
		var b Baseline
		if err := json.Unmarshal(out, &b); err != nil {
			t.Fatalf("parse base baseline at %s: %v", ref, err)
		}
		if b.Files == nil {
			b.Files = map[string]int{}
		}
		return b, true
	}
	return Baseline{}, false
}

func tempGuardScanSource(t *testing.T, src string) []Finding {
	t.Helper()
	findings, err := ScanTempGuardFile("extensions/planted/example.go", []byte(src))
	if err != nil {
		t.Fatalf("ScanTempGuardFile: %v\nsrc:\n%s", err, src)
	}
	return findings
}

func tempGuardHasKind(findings []Finding, kind FindingKind) bool {
	for _, f := range findings {
		if f.Kind == kind {
			return true
		}
	}
	return false
}

func TestTempGuardPredictableTempPathPositive(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "Join TempDir into MkdirAll",
			src: `package x
import ("os"; "path/filepath")
func f() {
	dir := filepath.Join(os.TempDir(), "app-name")
	os.MkdirAll(dir, 0o755)
}`,
		},
		{
			name: "TempDir concatenation into WriteFile",
			src: `package x
import "os"
func f() {
	p := os.TempDir() + "/foo"
	os.WriteFile(p, []byte("x"), 0o600)
}`,
		},
		{
			name: "literal /tmp path into Create",
			src: `package x
import "os"
func f() { os.Create("/tmp/foo") }`,
		},
		{
			name: "literal /var/tmp path into Mkdir",
			src: `package x
import "os"
func f() { os.Mkdir("/var/tmp/foo", 0o700) }`,
		},
		{
			name: "OpenFile with O_CREATE",
			src: `package x
import "os"
func f() { os.OpenFile("/tmp/foo", os.O_CREATE|os.O_RDWR, 0o600) }`,
		},
		{
			name: "OpenFile with unknown flags",
			src: `package x
import "os"
func flags() int { return os.O_RDWR }
func f() {
	fl := flags()
	os.OpenFile("/tmp/foo", fl, 0o600)
}`,
		},
		{
			name: "custom os alias",
			src: `package x
import o "os"
func f() {
	o.MkdirAll(o.TempDir()+"/app", 0o755)
}`,
		},
		{
			name: "dot import",
			src: `package x
import . "os"
func f() { WriteFile(TempDir()+"/app", []byte("x"), 0o600) }`,
		},
		{
			name: "path.Join provider",
			src: `package x
import ("os"; p "path")
func f() { os.WriteFile(p.Join(os.TempDir(), "x"), nil, 0o600) }`,
		},
		{
			name: "reassignment inside if block",
			src: `package x
import ("os"; "path/filepath")
func f(dataDir string) {
	dir := dataDir
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "app")
	}
	os.MkdirAll(dir, 0o700)
}`,
		},
		{
			name: "path derived through cmp.Or",
			src: `package x
import ("cmp"; "os")
func f(lockDir string) {
	dir := cmp.Or(lockDir, os.TempDir())
	os.MkdirAll(dir, 0o700)
}`,
		},
		{
			name: "file path derived from tainted directory variable",
			src: `package x
import ("os"; "path/filepath")
func f() {
	dir := filepath.Join(os.TempDir(), "app")
	out := filepath.Join(dir, "a.txt")
	os.WriteFile(out, nil, 0o600)
}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := tempGuardScanSource(t, tc.src)
			if !tempGuardHasKind(findings, KindPredictableTempPath) {
				t.Fatalf("expected predictable temp path finding, got %v", findings)
			}
		})
	}
}

func TestTempGuardPredictableTempPathNegative(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "HasPrefix read-only check is not a sink",
			src: `package x
import ("os"; "strings")
func f(clean string) {
	if strings.HasPrefix(clean, "/tmp/") {
		_ = os.Stdout
	}
}`,
		},
		{
			name: "OpenFile read-only flags excluded",
			src: `package x
import "os"
func f() { os.OpenFile("/tmp/foo", os.O_RDONLY, 0o600) }`,
		},
		{
			name: "read-only flag local variable excluded",
			src: `package x
import "os"
func f() {
	fl := os.O_RDONLY
	os.OpenFile("/tmp/foo", fl, 0o600)
}`,
		},
		{
			name: "MkdirTemp is the safe API and cleaned up",
			src: `package x
import "os"
func f() {
	dir, err := os.MkdirTemp(os.TempDir(), "app-")
	if err != nil { return }
	defer os.RemoveAll(dir)
}`,
		},
		{
			name: "CreateTemp next to target with rename is safe",
			src: `package x
import "os"
func f(path string) error {
	tmp, err := os.CreateTemp("/data", ".x-*")
	if err != nil { return err }
	defer os.Remove(tmp.Name())
	if err := tmp.Close(); err != nil { return err }
	return os.Rename(tmp.Name(), path)
}`,
		},
		{
			name: "shadowed os parameter does not resolve package",
			src: `package x
import "os"
func f(os string) {
	os.WriteFile("/tmp/foo", nil, 0o600)
}`,
		},
		{
			name: "closure parameter named os shadows package",
			src: `package x
import "os"
func f() {
	_ = func(os string) {
		os.WriteFile("/tmp/foo", nil, 0o600)
	}
}`,
		},
		{
			name: "receiver named os shadows package",
			src: `package x
import "os"
type app struct{}
func (os *app) save() {
	os.WriteFile("/tmp/foo", nil, 0o600)
}`,
		},
		{
			name: "parameter name beats same-named package const",
			src: `package x
import "os"
const tmpDir = "/tmp/package-const"
func f(tmpDir string) {
	os.MkdirAll(tmpDir, 0o700)
}`,
		},
		{
			name: "literal inside prefix helper argument is not a path sink",
			src: `package x
import "strings"
func f(clean string) bool {
	return strings.HasPrefix(clean, "/var/tmp/")
}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := tempGuardScanSource(t, tc.src)
			if tempGuardHasKind(findings, KindPredictableTempPath) {
				t.Fatalf("unexpected predictable temp path finding: %v", findings)
			}
		})
	}
}

func TestTempGuardUnremovedTempPositive(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "CreateTemp without cleanup",
			src: `package x
import "os"
func f() {
	f, err := os.CreateTemp("", "x-*")
	if err != nil { return }
	_ = f
}`,
		},
		{
			name: "MkdirTemp without cleanup",
			src: `package x
import "os"
func f() {
	dir, err := os.MkdirTemp("", "x-")
	if err != nil { return }
	_ = dir
}`,
		},
		{
			name: "custom alias CreateTemp",
			src: `package x
import o "os"
func f() {
	f, _ := o.CreateTemp("", "x-*")
	_ = f
}`,
		},
		{
			name: "Close alone does not remove the file",
			src: `package x
import "os"
func f() {
	f, _ := os.CreateTemp("", "x-*")
	f.Close()
}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := tempGuardScanSource(t, tc.src)
			if !tempGuardHasKind(findings, KindUnremovedTemp) {
				t.Fatalf("expected unremoved temp finding, got %v", findings)
			}
		})
	}
}

func TestTempGuardUnremovedTempNegative(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "defer Remove with f.Name",
			src: `package x
import "os"
func f() error {
	f, err := os.CreateTemp("", "x-*")
	if err != nil { return err }
	defer os.Remove(f.Name())
	return f.Close()
}`,
		},
		{
			name: "remove present in the function body counts as cleanup",
			src: `package x
import "os"
func f() error {
	f, err := os.CreateTemp("", "x-*")
	if err != nil { return err }
	if err := f.Write([]byte("x")); err != nil {
		os.Remove(f.Name())
		return err
	}
	return os.Rename(f.Name(), "/data/x")
}`,
		},
		{
			name: "derived name with defer Remove",
			src: `package x
import "os"
func f() {
	f, _ := os.CreateTemp("", "x-*")
	name := f.Name()
	defer os.Remove(name)
	_ = f
}`,
		},
		{
			name: "defer RemoveAll for MkdirTemp",
			src: `package x
import "os"
func f() {
	dir, _ := os.MkdirTemp("", "x-")
	defer os.RemoveAll(dir)
}`,
		},
		{
			name: "rename transfers the file",
			src: `package x
import "os"
func f(path string) error {
	f, _ := os.CreateTemp("", "x-*")
	return os.Rename(f.Name(), path)
}`,
		},
		{
			name: "return file handle escapes",
			src: `package x
import "os"
func f() (*os.File, error) {
	return os.CreateTemp("", "x-*")
}`,
		},
		{
			name: "return directory escapes",
			src: `package x
import "os"
func f() (string, error) {
	dir, err := os.MkdirTemp("", "x-")
	return dir, err
}`,
		},
		{
			name: "struct field assignment escapes",
			src: `package x
import "os"
type S struct{ f *os.File }
func f() *S {
	s := &S{}
	s.f, _ = os.CreateTemp("", "x-*")
	return s
}`,
		},
		{
			name: "package-level variable assignment escapes",
			src: `package x
import "os"
var global *os.File
func f() {
	global, _ = os.CreateTemp("", "x-*")
}`,
		},
		{
			name: "map index assignment escapes",
			src: `package x
import "os"
func f(m map[string]*os.File) {
	f, _ := os.CreateTemp("", "x-*")
	m["k"] = f
}`,
		},
		{
			name: "append into slice escapes",
			src: `package x
import "os"
func f(fs []*os.File) []*os.File {
	f, _ := os.CreateTemp("", "x-*")
	return append(fs, f)
}`,
		},
		{
			name: "passed to external function for takeover",
			src: `package x
import "os"
func take(*os.File) {}
func f() {
	f, _ := os.CreateTemp("", "x-*")
	take(f)
}`,
		},
		{
			name: "deferred closure removes captured directory",
			src: `package x
import "os"
func f() {
	dir, _ := os.MkdirTemp("", "x-")
	defer func() { _ = os.RemoveAll(dir) }()
}`,
		},
		{
			name: "cleanup inside nested closure captures outer file",
			src: `package x
import "os"
func f() {
	f, _ := os.CreateTemp("", "x-*")
	cleanup := func() { os.Remove(f.Name()) }
	cleanup()
}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := tempGuardScanSource(t, tc.src)
			if tempGuardHasKind(findings, KindUnremovedTemp) {
				t.Fatalf("unexpected unremoved temp finding: %v", findings)
			}
		})
	}
}

func TestTempGuardBaselineRatchet(t *testing.T) {
	baseline := map[string]int{
		"extensions/a/client.go": 1,
		"extensions/b/site.go":   2,
	}
	exact := []Finding{
		{File: "extensions/a/client.go", Line: 10, Kind: KindUnremovedTemp, Detail: "x"},
		{File: "extensions/b/site.go", Line: 20, Kind: KindPredictableTempPath, Detail: "y"},
		{File: "extensions/b/site.go", Line: 30, Kind: KindUnremovedTemp, Detail: "z"},
	}
	if problems := tempGuardEvaluateBaseline(exact, baseline); len(problems) != 0 {
		t.Fatalf("exact baseline match failed: %v", problems)
	}

	unlisted := append(append([]Finding(nil), exact...), Finding{
		File: "extensions/new/client.go", Line: 12, Kind: KindUnremovedTemp, Detail: "x",
	})
	problems := tempGuardEvaluateBaseline(unlisted, baseline)
	if len(problems) != 1 || !strings.Contains(problems[0], "extensions/new/client.go") ||
		!strings.Contains(problems[0], "baseline allows 0") {
		t.Fatalf("unlisted file regression not caught: %v", problems)
	}

	grown := append(append([]Finding(nil), exact...), Finding{
		File: "extensions/b/site.go", Line: 40, Kind: KindUnremovedTemp, Detail: "z",
	})
	problems = tempGuardEvaluateBaseline(grown, baseline)
	if len(problems) != 1 || !strings.Contains(problems[0], "extensions/b/site.go") ||
		!strings.Contains(problems[0], "found 3") {
		t.Fatalf("baseline growth not caught: %v", problems)
	}

	shrunk := exact[2:]
	problems = tempGuardEvaluateBaseline(shrunk, baseline)
	if len(problems) != 2 {
		t.Fatalf("expected tighten problems for both shrunk files, got %v", problems)
	}
	var sawA, sawB bool
	for _, p := range problems {
		switch {
		case strings.Contains(p, "extensions/a/client.go") && strings.Contains(p, "1 -> 0"):
			sawA = true
		case strings.Contains(p, "extensions/b/site.go") && strings.Contains(p, "2 -> 1"):
			sawB = true
		}
		if !strings.Contains(p, TempGuardBaselineFilename) || !strings.Contains(p, "UPDATE_TEMPGUARD_BASELINE=1") {
			t.Errorf("tighten message must name baseline and update env: %s", p)
		}
	}
	if !sawA || !sawB {
		t.Fatalf("missing shrink guidance: a=%v b=%v in %v", sawA, sawB, problems)
	}

	// The baseline JSON itself may only shrink relative to the base revision.
	if delta := EvaluateBaselineDelta(baseline, map[string]int{
		"extensions/a/client.go": 1,
		"extensions/b/site.go":   1,
	}); len(delta) != 0 {
		t.Fatalf("shrinking baseline rejected: %v", delta)
	}
	delta := EvaluateBaselineDelta(baseline, map[string]int{
		"extensions/a/client.go":   2,
		"extensions/new/client.go": 1,
	})
	if len(delta) != 2 {
		t.Fatalf("baseline rise/new entry not caught: %v", delta)
	}
}

func TestTempGuardFindRepoRoot(t *testing.T) {
	root := tempGuardFindRepoRoot(t)
	if _, err := os.Stat(filepath.Join(root, "extensions")); err != nil {
		t.Fatalf("root %q has no extensions dir: %v", root, err)
	}
}
