package httpguard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// permGuardFindRepoRoot walks up from the test working directory (the
// tools/httpguard package directory) until it finds the repository root. It
// deliberately uses os.Getwd instead of runtime.Caller so the test stays green
// under -trimpath.
func permGuardFindRepoRoot(t *testing.T) string {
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
			break
		}
		dir = parent
	}
	t.Fatalf("could not locate repository root from %q", wd)
	return ""
}

// TestPermGuardExtensionsNoNewInsecureFilePerm scans the real extensions/
// tree and enforces the shrink-only baseline. Set
// UPDATE_PERMGUARD_BASELINE=1 to regenerate it.
func TestPermGuardExtensionsNoNewInsecureFilePerm(t *testing.T) {
	repoRoot := permGuardFindRepoRoot(t)
	findings, checked, err := ScanPermGuardExtensionsDir(repoRoot)
	if err != nil {
		t.Fatalf("ScanPermGuardExtensionsDir: %v", err)
	}
	if checked == 0 {
		t.Fatal("no Go files under extensions/ were checked")
	}

	var baseline Baseline
	if os.Getenv("UPDATE_PERMGUARD_BASELINE") == "1" {
		actual := CountByFile(findings)
		baseline = Baseline{Description: permGuardBaselineDescription, Files: actual}
		if prev, ok := permGuardLoadBaselineAtBase(t, repoRoot); ok {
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
		if err := os.WriteFile(PermGuardBaselineFilename, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		baseline, err = LoadBaseline(PermGuardBaselineFilename)
		if err != nil {
			t.Fatalf("LoadBaseline: %v", err)
		}
	}

	t.Logf("checked %d non-test Go files under extensions/: %d insecure permission finding(s) across %d file(s)",
		checked, len(findings), len(CountByFile(findings)))

	if prev, ok := permGuardLoadBaselineAtBase(t, repoRoot); ok {
		for _, problem := range EvaluateBaselineDelta(prev.Files, baseline.Files) {
			t.Error(problem)
		}
	}
	for _, problem := range permGuardEvaluateBaseline(findings, baseline.Files) {
		t.Error(problem)
	}
}

// permGuardLoadBaselineAtBase reads the baseline as it exists at a base ref.
// CI_BASE_SHA is preferred; the local upstream/main remote-tracking ref is a
// fallback for local runs. A missing file means this is the introducing PR.
func permGuardLoadBaselineAtBase(t *testing.T, repoRoot string) (Baseline, bool) {
	t.Helper()
	var refs []string
	if sha := strings.TrimSpace(os.Getenv("CI_BASE_SHA")); sha != "" {
		refs = append(refs, sha)
	}
	if ref := strings.TrimSpace(os.Getenv("BASE_REF")); ref != "" {
		refs = append(refs, ref)
	}
	refs = append(refs, "upstream/main", "origin/main")

	rel := "tools/httpguard/" + PermGuardBaselineFilename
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

func permGuardScanSource(t *testing.T, src string) []Finding {
	t.Helper()
	findings, err := ScanPermGuardFile("extensions/planted/example.go", []byte(src))
	if err != nil {
		t.Fatalf("ScanPermGuardFile: %v\nsrc:\n%s", err, src)
	}
	return findings
}

func permGuardCountKinds(findings []Finding) map[FindingKind]int {
	counts := map[FindingKind]int{}
	for _, f := range findings {
		counts[f.Kind]++
	}
	return counts
}

func TestPermGuardDetectsWorldWritable(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "default os.WriteFile octal 0666",
			src: `package p
import "os"
func f() { _ = os.WriteFile("data.txt", nil, 0666) }
`,
		},
		{
			name: "MkdirAll 0777",
			src: `package p
import "os"
func f() { _ = os.MkdirAll("data", 0777) }
`,
		},
		{
			name: "OpenFile O_CREATE decimal mode",
			src: `package p
import "os"
func f() { _, _ = os.OpenFile("data.txt", os.O_CREATE|os.O_WRONLY, 438) }
`,
		},
		{
			name: "Chmod hex 0x1B6",
			src: `package p
import "os"
func f() { _ = os.Chmod("data.txt", 0x1B6) }
`,
		},
		{
			name: "custom os alias",
			src: `package p
import osalias "os"
func f() { _ = osalias.WriteFile("data.txt", nil, 0666) }
`,
		},
		{
			name: "dot import os",
			src: `package p
import . "os"
func f() { _ = WriteFile("data.txt", nil, 0666) }
`,
		},
		{
			name: "pluginkit default import",
			src: `package p
import "github.com/nwverse/persona-extensions/pluginkit"
func f() { _ = pluginkit.WriteFileAtomic("data.txt", nil, 0666) }
`,
		},
		{
			name: "pluginkit custom alias",
			src: `package p
import pk "github.com/nwverse/persona-extensions/pluginkit"
func f() { _ = pk.WriteFileAtomic("data.txt", nil, 0777) }
`,
		},
		{
			name: "pluginkit dot import",
			src: `package p
import . "github.com/nwverse/persona-extensions/pluginkit"
func f() { _ = WriteFileAtomic("data.txt", nil, 0662) }
`,
		},
		{
			name: "os.FileMode wrapper with bitwise or",
			src: `package p
import "os"
func f() { _ = os.WriteFile("data.txt", nil, os.FileMode(0o600|0o002)) }
`,
		},
		{
			name: "same-file const mode",
			src: `package p
import "os"
const sharedMode = 0o666
func f() { _ = os.WriteFile("data.txt", nil, sharedMode) }
`,
		},
		{
			name: "typed FileMode const",
			src: `package p
import "os"
const sharedMode os.FileMode = 0o777
func f() { _ = os.Chmod("data.txt", sharedMode) }
`,
		},
		{
			name: "unknown flags but explicit nonzero mode",
			src: `package p
import "os"
func unknownFlags() int { return 0 }
func f() { _, _ = os.OpenFile("data.txt", unknownFlags(), 0666) }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := permGuardScanSource(t, tc.src)
			counts := permGuardCountKinds(findings)
			if counts[PermGuardKindWorldWritable] != 1 {
				t.Fatalf("want exactly 1 world-writable finding, got %v", findings)
			}
		})
	}
}

func TestPermGuardDetectsSensitiveGroupOther(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "token json 0644",
			src: `package p
import "os"
func f() { _ = os.WriteFile("tokens.json", nil, 0o644) }
`,
		},
		{
			name: "auth token path 0640",
			src: `package p
import "os"
func f() { _ = os.WriteFile("config/auth_token", nil, 0o640) }
`,
		},
		{
			name: "pem key 0644",
			src: `package p
import "os"
func f() { _ = os.WriteFile("server.pem", nil, 0644) }
`,
		},
		{
			name: "sqlite db 0664",
			src: `package p
import "os"
func f() { _ = os.WriteFile("app.sqlite3", nil, 0o664) }
`,
		},
		{
			name: "state.json",
			src: `package p
import "os"
func f() { _ = os.WriteFile("state.json", nil, 0o644) }
`,
		},
		{
			name: "cookie file via Chmod",
			src: `package p
import "os"
func f() { _ = os.Chmod("session_cookie.txt", 0o644) }
`,
		},
		{
			name: "password via MkdirAll not applicable; WriteFile passwd",
			src: `package p
import "os"
func f() { _ = os.WriteFile("passwd", nil, 0o644) }
`,
		},
		{
			name: "api_key compound",
			src: `package p
import "os"
func f() { _ = os.WriteFile("api_key.json", nil, 0o644) }
`,
		},
		{
			name: "camelCase secretPath field",
			src: `package p
import "os"
func f(cfg struct{ secretPath string }) {
	_ = os.WriteFile(cfg.secretPath, nil, 0644)
}
`,
		},
		{
			name: "same-function path variable built with Join",
			src: `package p
import (
	"os"
	"path/filepath"
)
func f(dir string) {
	p := filepath.Join(dir, "oauth_token.json")
	_ = os.WriteFile(p, nil, 0644)
}
`,
		},
		{
			name: "bitwise const mode",
			src: `package p
import "os"
const m = 0o600 | 0o044
func f() { _ = os.WriteFile("secret.json", nil, m) }
`,
		},
		{
			name: "fs.FileMode wrapper",
			src: `package p
import (
	"os"
	"io/fs"
)
func f() { _ = os.WriteFile("key.pem", nil, fs.FileMode(0644)) }
`,
		},
		{
			name: "OpenFile with O_CREATE",
			src: `package p
import "os"
func f() { _, _ = os.OpenFile("session.db", os.O_CREATE|os.O_RDWR, 0644) }
`,
		},
		{
			name: "pluginkit atomic store.json",
			src: `package p
import "github.com/nwverse/persona-extensions/pluginkit"
func f() { _ = pluginkit.WriteFileAtomic("store.json", nil, 0644) }
`,
		},
		{
			name: "sensitive directory MkdirAll 0755",
			src: `package p
import "os"
func f() { _ = os.MkdirAll("/home/u/.config/credentials", 0755) }
`,
		},
		{
			name: "decimal literal mode",
			src: `package p
import "os"
func f() { _ = os.WriteFile("token", nil, 420) }
`,
		},
		{
			name: "private_key compound",
			src: `package p
import "os"
func f() { _ = os.WriteFile("private_key", nil, 0644) }
`,
		},
		{
			name: "privkey segment",
			src: `package p
import "os"
func f() { _ = os.WriteFile("oauth.privkey", nil, 0644) }
`,
		},
		{
			name: "state.json inside filepath.Join",
			src: `package p
import (
	"os"
	"path/filepath"
)
func f(dir string) {
	p := filepath.Join(dir, "state.json")
	_ = os.WriteFile(p, nil, 0o644)
}
`,
		},
		{
			name: "store.json inside filepath.Join",
			src: `package p
import (
	"os"
	"path/filepath"
)
func f(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "store.json"), nil, 0644)
}
`,
		},
		{
			name: "token.json under cache dir still flagged",
			src: `package p
import (
	"os"
	"path/filepath"
)
func f(cacheDir string) {
	p := filepath.Join(cacheDir, "token.json")
	_ = os.WriteFile(p, nil, 0644)
}
`,
		},
		{
			name: "token report under export dir still flagged",
			src: `package p
import (
	"os"
	"path/filepath"
)
func f() {
	_ = os.WriteFile(filepath.Join("exports", "token-report.json"), nil, 0644)
}
`,
		},
		{
			name: "function-local const mode evaluated",
			src: `package p
import "os"
func f() {
	const mode = 0o644
	_ = os.WriteFile("token.json", nil, mode)
}
`,
		},
		{
			name: "package-level O_CREATE flags const",
			src: `package p
import "os"
const flags = os.O_CREATE | os.O_WRONLY
func f() { _, _ = os.OpenFile("session.db", flags, 0644) }
`,
		},
		{
			name: "aliased io/fs FileMode wrapper",
			src: `package p
import (
	"os"
	fsmode "io/fs"
)
func f() { _ = os.WriteFile("key.pem", nil, fsmode.FileMode(0644)) }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := permGuardScanSource(t, tc.src)
			counts := permGuardCountKinds(findings)
			if counts[PermGuardKindSensitiveFile] != 1 {
				t.Fatalf("want exactly 1 sensitive finding, got %v", findings)
			}
			if counts[PermGuardKindWorldWritable] != 0 {
				t.Fatalf("0644-class mode must not be world-writable, got %v", findings)
			}
		})
	}
}

func TestPermGuardSafeModesAndNonSensitivePaths(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "sensitive file 0600",
			src: `package p
import "os"
func f() { _ = os.WriteFile("token.json", nil, 0600) }
`,
		},
		{
			name: "sensitive directory 0700",
			src: `package p
import "os"
func f() { _ = os.MkdirAll("tokens", 0700) }
`,
		},
		{
			name: "ordinary file 0644",
			src: `package p
import "os"
func f() { _ = os.WriteFile("notes.txt", nil, 0644) }
`,
		},
		{
			name: "ordinary report json 0644",
			src: `package p
import "os"
func f() { _ = os.WriteFile("summary.json", nil, 0644) }
`,
		},
		{
			name: "OpenFile O_RDONLY excludes create even with 0666",
			src: `package p
import "os"
func f() { _, _ = os.OpenFile("token.json", os.O_RDONLY, 0666) }
`,
		},
		{
			name: "OpenFile O_RDWR excludes create",
			src: `package p
import "os"
func f() { _, _ = os.OpenFile("token.json", os.O_RDWR, 0644) }
`,
		},
		{
			name: "custom non-os package same method name ignored",
			src: `package p
import "github.com/example/other"
func f(o other.Client) { _ = o.WriteFile("token.json", nil, 0666) }
`,
		},
		{
			name: "non-os ModePerm selector is not a known mode",
			src: `package p
import (
	"os"
	"github.com/example/other"
)
func f() { _ = os.WriteFile("token.json", nil, other.ModePerm) }
`,
		},
		{
			name: "non-os FileMode wrapper is not evaluated",
			src: `package p
import (
	"os"
	"github.com/example/other"
)
func f() { _ = os.WriteFile("token.json", nil, other.FileMode(0666)) }
`,
		},
		{
			name: "non-os O_RDONLY selector is not an os flag",
			src: `package p
import (
	"os"
	"github.com/example/other"
)
func f() { _, _ = os.OpenFile("token.json", other.O_RDONLY, 0644) }
`,
		},
		{
			name: "unresolvable mode is not reported",
			src: `package p
import "os"
func dynamic() os.FileMode { return 0 }
func f() { _ = os.WriteFile("token.json", nil, dynamic()) }
`,
		},
		{
			name: "README with keyword in body path",
			src: `package p
import "os"
func f() { _ = os.WriteFile("docs/token-guide.md", nil, 0644) }
`,
		},
		{
			name: "SKILL.md ignored",
			src: `package p
import "os"
func f() { _ = os.WriteFile("SKILL.md", nil, 0644) }
`,
		},
		{
			name: "icon asset ignored",
			src: `package p
import "os"
func f() { _ = os.WriteFile("assets/token-icon.svg", nil, 0644) }
`,
		},
		{
			name: "ordinary test fixture name ignored at file level",
			src: `package p
import "os"
func f() { _ = os.WriteFile("testdata/notes.json", nil, 0644) }
`,
		},
		{
			name: "exported report without sensitive name ignored",
			src: `package p
import "os"
func f() { _ = os.WriteFile("exports/usage-report.json", nil, 0644) }
`,
		},
		{
			name: "worktree cache key directory not a credential",
			src: `package p
import (
	"os"
	"path/filepath"
)
func f(dir, pathKey string) { _ = os.MkdirAll(filepath.Join(dir, pathKey), 0755) }
`,
		},
		{
			name: "generic key variable name is not high-confidence",
			src: `package p
import "os"
func f(keyPath string) { _ = os.WriteFile(keyPath, nil, 0644) }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := permGuardScanSource(t, tc.src)
			if len(findings) != 0 {
				t.Fatalf("want 0 findings, got %v", findings)
			}
		})
	}
}

func TestPermGuardWorldWritableStillFiresForPublicArtifacts(t *testing.T) {
	src := `package p
import "os"
func f() { _ = os.WriteFile("README.md", nil, 0666) }
`
	findings := permGuardScanSource(t, src)
	counts := permGuardCountKinds(findings)
	if counts[PermGuardKindWorldWritable] != 1 {
		t.Fatalf("world-writable must not be suppressed by public-artifact path, got %v", findings)
	}
	if counts[PermGuardKindSensitiveFile] != 0 {
		t.Fatalf("README must not be sensitive, got %v", findings)
	}
}

func TestPermGuardCrossFilePackageConstAndTreeSkip(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "extensions", "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// const defined in a sibling file of the same package.
	if err := os.WriteFile(filepath.Join(dir, "consts.go"), []byte(`package demo
import "os"
const sharedMode os.FileMode = 0o644
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "store.go"), []byte(`package demo
import "os"
func write() { _ = os.WriteFile("token.json", nil, sharedMode) }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// test file and testdata must be skipped.
	if err := os.WriteFile(filepath.Join(dir, "store_test.go"), []byte(`package demo
import "os"
func t() { _ = os.WriteFile("token.json", nil, 0666) }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	testdata := filepath.Join(dir, "testdata")
	if err := os.MkdirAll(testdata, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(testdata, "x.go"), []byte(`package testdata
import "os"
func f() { _ = os.WriteFile("token.json", nil, 0666) }
`), 0o644); err != nil {
		t.Fatal(err)
	}

	findings, checked, err := ScanPermGuardExtensionsDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if checked != 2 {
		t.Fatalf("checked = %d, want 2 non-test Go files (test and testdata skipped)", checked)
	}
	if len(findings) != 1 {
		t.Fatalf("want 1 cross-file const finding, got %v", findings)
	}
	if findings[0].Kind != PermGuardKindSensitiveFile {
		t.Fatalf("unexpected kind %q: %v", findings[0].Kind, findings[0])
	}
	if !strings.Contains(findings[0].Detail, "0o644") {
		t.Fatalf("cross-file const sharedMode should evaluate to 0o644: %v", findings[0])
	}
}

func TestPermGuardCrossFileStringConstPath(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "extensions", "secretstore")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "consts.go"), []byte(`package secretstore
import "os"

const tokenFile = "tokens.db"
const mode os.FileMode = 0o644
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "store.go"), []byte(`package secretstore
import "os"

func write() { _ = os.WriteFile(tokenFile, nil, mode) }
`), 0o644); err != nil {
		t.Fatal(err)
	}

	findings, checked, err := ScanPermGuardExtensionsDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if checked != 2 || len(findings) != 1 {
		t.Fatalf("checked=%d findings=%v", checked, findings)
	}
	if findings[0].Kind != PermGuardKindSensitiveFile {
		t.Fatalf("unexpected kind: %v", findings[0])
	}
	if !strings.Contains(findings[0].Detail, "tokens.db") {
		t.Fatalf("cross-file string const path not resolved: %v", findings[0])
	}
}

func TestPermGuardScopeShadowing(t *testing.T) {
	t.Run("parameter shadows risky package const and is not reported", func(t *testing.T) {
		src := `package p
import "os"
const mode = 0o666
func f(mode os.FileMode) { _ = os.WriteFile("notes.txt", nil, mode) }
`
		if findings := permGuardScanSource(t, src); len(findings) != 0 {
			t.Fatalf("parameter must not resolve to package const 0666: %v", findings)
		}
	})

	t.Run("parameter on sensitive path stays unknown instead of package value", func(t *testing.T) {
		src := `package p
import "os"
const mode = 0o666
func f(mode os.FileMode) { _ = os.WriteFile("token.json", nil, mode) }
`
		if findings := permGuardScanSource(t, src); len(findings) != 0 {
			t.Fatalf("parameter must not be substituted with package const: %v", findings)
		}
	})

	t.Run("parameter flags shadow package O_CREATE const", func(t *testing.T) {
		src := `package p
import "os"
const flags = os.O_CREATE | os.O_WRONLY
func f(flags int) { _, _ = os.OpenFile("token.json", flags, 0o644) }
`
		if findings := permGuardScanSource(t, src); len(findings) != 0 {
			t.Fatalf("parameter flags must not inherit package O_CREATE const: %v", findings)
		}
	})

	t.Run("reassigned local with constant risky value is still detected", func(t *testing.T) {
		src := `package p
import "os"
const mode = 0o600
func f() {
	mode := os.FileMode(0o644)
	mode = 0o644
	_ = os.WriteFile("token.json", nil, mode)
}
`
		findings := permGuardScanSource(t, src)
		counts := permGuardCountKinds(findings)
		if counts[PermGuardKindSensitiveFile] != 1 || counts[PermGuardKindWorldWritable] != 0 {
			t.Fatalf("reassigned local should resolve to its own 0644 value, got %v", findings)
		}
	})

	t.Run("var then risky assignment is detected", func(t *testing.T) {
		src := `package p
import "os"
const mode = 0o600
func f() {
	var mode os.FileMode
	mode = 0o644
	_ = os.WriteFile("token.json", nil, mode)
}
`
		findings := permGuardScanSource(t, src)
		if len(findings) != 1 || findings[0].Kind != PermGuardKindSensitiveFile {
			t.Fatalf("assignment-only local should resolve 0644, got %v", findings)
		}
	})

	t.Run("divergent reassignment stays unknown and never uses package const", func(t *testing.T) {
		src := `package p
import "os"
const mode = 0o666
func f() {
	mode := 0o644
	mode = 0o600
	_ = os.WriteFile("token.json", nil, mode)
}
`
		if findings := permGuardScanSource(t, src); len(findings) != 0 {
			t.Fatalf("divergent local must not fall back to package const 0666: %v", findings)
		}
	})

	t.Run("unshadowed package const still resolves", func(t *testing.T) {
		src := `package p
import "os"
const mode = 0o666
func f() { _ = os.WriteFile("notes.txt", nil, mode) }
`
		findings := permGuardScanSource(t, src)
		counts := permGuardCountKinds(findings)
		if counts[PermGuardKindWorldWritable] != 1 {
			t.Fatalf("unshadowed package const should resolve, got %v", findings)
		}
	})
}

func TestPermGuardOpaqueBindings(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "parameter assigned inside a branch is not folded",
			src: `package p
import "os"
const mode = 0o666
func f(mode os.FileMode) {
	if mode == 0 {
		mode = 0o666
	}
	_ = os.WriteFile("notes.txt", nil, mode)
}
`,
		},
		{
			name: "parameter compound assignment is opaque",
			src: `package p
import "os"
const mode = 0o666
func f(mode os.FileMode) {
	mode |= 0o006
	_ = os.WriteFile("notes.txt", nil, mode)
}
`,
		},
		{
			name: "receiver name shadows package const and is opaque",
			src: `package p
import "os"
const mode = 0o666
type worker struct{}
func (mode worker) run() { _ = os.WriteFile("notes.txt", nil, mode) }
`,
		},
		{
			name: "range variable is opaque",
			src: `package p
import "os"
const mode = 0o666
func f(modes []os.FileMode) {
	for _, mode := range modes {
		_ = os.WriteFile("notes.txt", nil, mode)
	}
}
`,
		},
		{
			name: "multi-return unpacking target is opaque",
			src: `package p
import "os"
const mode = 0o666
func newMode() (os.FileMode, error) { return 0, nil }
func f() {
	mode, _ := newMode()
	_ = os.WriteFile("notes.txt", nil, mode)
}
`,
		},
		{
			name: "nested closure parameter shadows package const",
			src: `package p
import "os"
const mode = 0o666
func f() {
	g := func(mode os.FileMode) { _ = os.WriteFile("notes.txt", nil, mode) }
	_ = g
}
`,
		},
		{
			name: "nested closure result shadows package const",
			src: `package p
import "os"
const mode = 0o666
func f() {
	g := func() (mode os.FileMode) { return 0 }
	_ = g
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if findings := permGuardScanSource(t, tc.src); len(findings) != 0 {
				t.Fatalf("opaque binding must not resolve to a constant: %v", findings)
			}
		})
	}

	// Positive control: a plain local with a constant value is still detected.
	t.Run("plain local constant still folds", func(t *testing.T) {
		src := `package p
import "os"
func f() {
	mode := 0o666
	_ = os.WriteFile("notes.txt", nil, mode)
}
`
		findings := permGuardScanSource(t, src)
		if len(findings) != 1 || findings[0].Kind != PermGuardKindWorldWritable {
			t.Fatalf("plain local constant should still be reported: %v", findings)
		}
	})
}

func TestPermGuardBaselineRatchet(t *testing.T) {
	baseline := map[string]int{
		"extensions/a/client.go": 1,
		"extensions/b/site.go":   2,
	}
	exact := []Finding{
		{File: "extensions/a/client.go", Line: 10, Kind: PermGuardKindWorldWritable, Detail: "mode 0o666"},
		{File: "extensions/b/site.go", Line: 20, Kind: PermGuardKindSensitiveFile, Detail: "token"},
		{File: "extensions/b/site.go", Line: 30, Kind: PermGuardKindWorldWritable, Detail: "mode 0o777"},
	}
	if problems := permGuardEvaluateBaseline(exact, baseline); len(problems) != 0 {
		t.Fatalf("exact baseline match failed: %v", problems)
	}

	unlisted := append(append([]Finding(nil), exact...), Finding{
		File: "extensions/new/client.go", Line: 12, Kind: PermGuardKindWorldWritable, Detail: "mode 0o666",
	})
	problems := permGuardEvaluateBaseline(unlisted, baseline)
	if len(problems) != 1 || !strings.Contains(problems[0], "extensions/new/client.go") ||
		!strings.Contains(problems[0], "baseline allows 0") {
		t.Fatalf("unlisted file regression not caught: %v", problems)
	}

	grown := append(append([]Finding(nil), exact...), Finding{
		File: "extensions/b/site.go", Line: 40, Kind: PermGuardKindSensitiveFile, Detail: "secret",
	})
	problems = permGuardEvaluateBaseline(grown, baseline)
	if len(problems) != 1 || !strings.Contains(problems[0], "extensions/b/site.go") ||
		!strings.Contains(problems[0], "found 3") {
		t.Fatalf("baseline growth not caught: %v", problems)
	}

	shrunk := exact[2:]
	problems = permGuardEvaluateBaseline(shrunk, baseline)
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
		if !strings.Contains(p, PermGuardBaselineFilename) || !strings.Contains(p, "UPDATE_PERMGUARD_BASELINE=1") {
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

func TestPermGuardFindRepoRoot(t *testing.T) {
	root := permGuardFindRepoRoot(t)
	if _, err := os.Stat(filepath.Join(root, "extensions")); err != nil {
		t.Fatalf("root %q has no extensions dir: %v", root, err)
	}
}
