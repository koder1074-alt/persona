package httpguard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fileCloseGuardTestScan parses a single-file source and returns findings.
func fileCloseGuardTestScan(t *testing.T, src string) []FileCloseGuardFinding {
	t.Helper()
	findings, err := FileCloseGuardScanFile("extensions/example/client.go", []byte(src))
	if err != nil {
		t.Fatalf("FileCloseGuardScanFile: %v\nsource:\n%s", err, src)
	}
	return findings
}

func fileCloseGuardTestRequireCount(t *testing.T, name, src string, want int) {
	t.Helper()
	findings := fileCloseGuardTestScan(t, src)
	if len(findings) != want {
		t.Fatalf("%s: want %d finding(s), got %d: %+v\nsource:\n%s", name, want, len(findings), findings, src)
	}
}

const fileCloseGuardTestPreamble = `package example

import (
	"os"
)

`

func fileCloseGuardTestFunc(body string) string {
	return fileCloseGuardTestPreamble + `func f(path string) error {
` + body + `
	return nil
}
`
}

func TestFileCloseGuardDetectsOpenFamily(t *testing.T) {
	cases := map[string]string{
		"Open":     `fh, _ := os.Open(path); _ = fh`,
		"OpenFile": `fh, _ := os.OpenFile(path, 0, 0o600); _ = fh`,
		"Create":   `fh, _ := os.Create(path); _ = fh`,
	}
	for name, body := range cases {
		fileCloseGuardTestRequireCount(t, name, fileCloseGuardTestFunc(body), 1)
	}
}

func TestFileCloseGuardImportAliasAndDot(t *testing.T) {
	aliased := `package example

import o "os"

func f(path string) {
	fh, _ := o.Open(path)
	_ = fh
}
`
	fileCloseGuardTestRequireCount(t, "custom alias", aliased, 1)

	dot := `package example

import . "os"

func f(path string) {
	fh, _ := Open(path)
	_ = fh
}
`
	fileCloseGuardTestRequireCount(t, "dot import", dot, 1)

	blank := `package example

import _ "os"

func f(path string) {
	_ = path
}
`
	fileCloseGuardTestRequireCount(t, "blank import", blank, 0)
}

func TestFileCloseGuardDirectAndDeferredClose(t *testing.T) {
	fileCloseGuardTestRequireCount(t, "direct Close", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
fh.Close()`), 0)

	fileCloseGuardTestRequireCount(t, "defer Close", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
defer fh.Close()`), 0)

	// The standard error guard must not be reported: the handle is nil on the
	// error path and the defer closes it on success.
	fileCloseGuardTestRequireCount(t, "error guard then defer", fileCloseGuardTestFunc(`
fh, err := os.Open(path)
if err != nil {
	return err
}
defer fh.Close()`), 0)

	// Without a close after the guard, the success path still leaks.
	fileCloseGuardTestRequireCount(t, "error guard but no close", fileCloseGuardTestFunc(`
fh, err := os.Open(path)
if err != nil {
	return err
}
_ = fh`), 1)
}

func TestFileCloseGuardClosureCapture(t *testing.T) {
	// Deferred closure capturing the outer handle closes it.
	deferredClosure := fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
defer func() { fh.Close() }()`)
	fileCloseGuardTestRequireCount(t, "deferred closure capture", deferredClosure, 0)

	// A closure that is merely stored must not prove the outer handle closed.
	stored := fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
cb := func() { fh.Close() }
_ = cb`)
	fileCloseGuardTestRequireCount(t, "stored closure does not close", stored, 1)

	// An immediately invoked closure closing its parameter is real.
	iife := `package example

import "os"

func f(path string) {
	fh, _ := os.Open(path)
	func(x *os.File) { x.Close() }(fh)
}
`
	fileCloseGuardTestRequireCount(t, "iife parameter close", iife, 0)

	// A handle opened inside a non-executed closure is a real leak there.
	inner := fileCloseGuardTestFunc(`
cb := func() {
	fh, _ := os.Open(path)
	_ = fh
}
_ = cb`)
	fileCloseGuardTestRequireCount(t, "leak inside stored closure", inner, 1)
}

func TestFileCloseGuardReassignmentKeepsOldAllocation(t *testing.T) {
	// First handle closed; second handle leaks.
	fileCloseGuardTestRequireCount(t, "close then reopen", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
fh.Close()
fh, _ = os.Open(path)
_ = fh`), 1)

	// Reusing the name orphans the first allocation and leaks the second too.
	fileCloseGuardTestRequireCount(t, "reuse without close", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
fh, _ = os.Open(path)
_ = fh`), 2)
}

func TestFileCloseGuardMultiAssignSnapshotSwap(t *testing.T) {
	src := fileCloseGuardTestFunc(`
a, _ := os.Open("a")
b, _ := os.Open("b")
a, b = b, a
a.Close()
b.Close()`)
	fileCloseGuardTestRequireCount(t, "swap then close both", src, 0)

	// Closing only the swapped-in a leaves b (formerly a) open.
	src = fileCloseGuardTestFunc(`
a, _ := os.Open("a")
b, _ := os.Open("b")
a, b = b, a
a.Close()`)
	fileCloseGuardTestRequireCount(t, "swap one close", src, 1)
}

func TestFileCloseGuardSelectorFirstLHSIsEscape(t *testing.T) {
	src := `package example

import "os"

type S struct{ f *os.File }

func f(s *S, path string) error {
	var err error
	s.f, err = os.Open(path)
	if err != nil {
		return err
	}
	return nil
}
`
	fileCloseGuardTestRequireCount(t, "field store with err second", src, 0)

	src = `package example

import "os"

type S struct{ f *os.File }

func f(s *S, path string) {
	s.f, _ = os.Open(path)
}
`
	fileCloseGuardTestRequireCount(t, "field store blank err", src, 0)
}

func TestFileCloseGuardBranchAND(t *testing.T) {
	// One branch closes, the implicit path does not: still a leak.
	fileCloseGuardTestRequireCount(t, "if closes only then", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
if cond { fh.Close() }`), 1)

	// Both arms close: safe.
	fileCloseGuardTestRequireCount(t, "if else both close", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
if cond {
	fh.Close()
} else {
	fh.Close()
}`), 0)

	// One arm returns the handle, the implicit path does not: leak.
	fileCloseGuardTestRequireCount(t, "if returns one path", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
if cond { return fh }
_ = fh`), 1)

	// err == nil guard closing only the success branch is safe: the uncovered
	// path is the error path where the handle is nil.
	fileCloseGuardTestRequireCount(t, "err==nil close", fileCloseGuardTestFunc(`
fh, err := os.Open(path)
if err == nil { fh.Close() }`), 0)

	// Switch without default leaves an uncovered path open.
	fileCloseGuardTestRequireCount(t, "switch missing default", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
switch n {
case 1: fh.Close()
case 2: fh.Close()
}`), 1)

	// Switch with default closes on every path.
	fileCloseGuardTestRequireCount(t, "switch default closes", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
switch n {
case 1: fh.Close()
default: fh.Close()
}`), 0)

	// Select with every case closing: whichever case is selected closes it.
	fileCloseGuardTestRequireCount(t, "select cases close", `package example

import "os"

func f(ch chan struct{}, path string) {
	fh, _ := os.Open(path)
	select {
	case <-ch:
		fh.Close()
	default:
		fh.Close()
	}
}
`, 0)
}

func TestFileCloseGuardHostSlots(t *testing.T) {
	store := `package example

import "os"

type S struct{ f, g *os.File }

func f(s *S, path string) {
	fh, _ := os.Open(path)
	s.f = fh
}
`
	fileCloseGuardTestRequireCount(t, "struct field store", store, 0)

	// Overwriting the field orphans the old handle when the name is not closed.
	overwrite := `package example

import "os"

type S struct{ f *os.File }

func f(s *S, path string) {
	fh1, _ := os.Open("a")
	s.f = fh1
	fh2, _ := os.Open("b")
	s.f = fh2
	_ = fh1
}
`
	fileCloseGuardTestRequireCount(t, "field overwrite invalidates old", overwrite, 1)

	// Clearing one field keeps the sibling slot alive.
	sibling := `package example

import "os"

type S struct{ f, g *os.File }

func f(s *S, path string) {
	fh1, _ := os.Open("a")
	fh2, _ := os.Open("b")
	s.f = fh1
	s.g = fh2
	s.f = nil
	_ = fh1
}
`
	fileCloseGuardTestRequireCount(t, "sibling slot preserved", sibling, 1)

	// Replacing a parent struct invalidates descendant slots.
	parent := `package example

import "os"

type Inner struct{ f, g *os.File }
type S struct{ inner Inner }

func f(s *S, path string) {
	fh1, _ := os.Open("a")
	fh2, _ := os.Open("b")
	s.inner.f = fh1
	s.inner.g = fh2
	s.inner = Inner{}
	_ = fh1
	_ = fh2
}
`
	fileCloseGuardTestRequireCount(t, "parent overwrite invalidates children", parent, 2)

	// Slice and map storage is ownership transfer.
	containers := `package example

import "os"

func f(path string) {
	fh, _ := os.Open(path)
	sl := []*os.File{fh}
	m := map[string]*os.File{"k": fh}
	sl[0] = fh
	m["x"] = fh
	_ = sl
	_ = m
}
`
	fileCloseGuardTestRequireCount(t, "slice and map store", containers, 0)
}

func TestFileCloseGuardReturnGlobalAndNamedResult(t *testing.T) {
	fileCloseGuardTestRequireCount(t, "return", fileCloseGuardTestFunc(`
fh, _ := os.Open(path)
return fh`), 0)

	global := `package example

import "os"

var globalFile *os.File

func f(path string) {
	fh, _ := os.Open(path)
	globalFile = fh
}
`
	fileCloseGuardTestRequireCount(t, "global store", global, 0)

	named := `package example

import "os"

func f(path string) (out *os.File) {
	fh, _ := os.Open(path)
	out = fh
	return
}
`
	fileCloseGuardTestRequireCount(t, "named result bare return", named, 0)
}

func TestFileCloseGuardNonOwningStdlib(t *testing.T) {
	calls := []string{
		"io.ReadAll(fh)",
		"io.Copy(w, fh)",
		"io.ReadFull(fh, buf)",
		"bufio.NewScanner(fh)",
		"bufio.NewReader(fh)",
		"bufio.NewWriter(fh)",
		"json.NewDecoder(fh)",
		"json.NewEncoder(fh)",
		"xml.NewDecoder(fh)",
		"csv.NewReader(fh)",
		"fmt.Fprint(os.Stdout, fh)",
		"fmt.Fprintf(os.Stdout, \"%v\", fh)",
		"fmt.Fscan(fh, &v)",
		"fmt.Fscanln(fh, &v)",
		"os.Stat(path)",
	}
	for _, call := range calls {
		src := `package example

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
)

func f(path string) {
	fh, _ := os.Open(path)
	w := io.Discard
	buf := make([]byte, 4)
	var v int
	_ = ` + call + `
}
`
		fileCloseGuardTestRequireCount(t, "non-owning: "+call, src, 1)
	}
}

func TestFileCloseGuardCustomOwner(t *testing.T) {
	localOwner := `package example

import "os"

func takeFile(f *os.File) {
	f.Close()
}

func f(path string) {
	fh, _ := os.Open(path)
	takeFile(fh)
}
`
	fileCloseGuardTestRequireCount(t, "same-package owner function", localOwner, 0)

	methodOwner := `package example

import "os"

type Cleaner struct{}

func (c *Cleaner) CloseFile(f *os.File) {
	f.Close()
}

func f(path string) {
	fh, _ := os.Open(path)
	c := &Cleaner{}
	c.CloseFile(fh)
}
`
	fileCloseGuardTestRequireCount(t, "owner method", methodOwner, 0)

	// An owner that does not close the parameter must not be recognized.
	nonOwner := `package example

import "os"

func useFile(f *os.File) {
	_ = f.Name()
}

func f(path string) {
	fh, _ := os.Open(path)
	useFile(fh)
}
`
	fileCloseGuardTestRequireCount(t, "non-closing custom function", nonOwner, 1)
}

func TestFileCloseGuardParametersAreExternal(t *testing.T) {
	src := `package example

import "os"

func h(f *os.File) {
	_ = f
}
`
	fileCloseGuardTestRequireCount(t, "open parameter not reported", src, 0)

	src = `package example

import "os"

func h(f *os.File) {
	f.Close()
}
`
	fileCloseGuardTestRequireCount(t, "parameter closed", src, 0)
}

func TestFileCloseGuardReturnedClosureOwnsHandle(t *testing.T) {
	// The returned closure closes the captured lock handle: ownership leaves
	// the function and the handle must not be reported.
	src := `package example

import "os"

func lock(path string) func() {
	f, _ := os.OpenFile(path, 0, 0o600)
	return func() { f.Close() }
}
`
	fileCloseGuardTestRequireCount(t, "returned closing closure", src, 0)

	// A returned closure that only reads still owns the captured handle.
	src = `package example

import "os"

func holder(path string) func() string {
	f, _ := os.Open(path)
	return func() string { return f.Name() }
}
`
	fileCloseGuardTestRequireCount(t, "returned capturing closure", src, 0)
}

func TestFileCloseGuardErrorsIsGuard(t *testing.T) {
	src := `package example

import (
	"errors"
	"os"
)

func load(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	_ = f
	return nil
}
`
	fileCloseGuardTestRequireCount(t, "errors.Is then err guard", src, 0)

	// Retry loop with a compound errors.Is condition: the failure branch has
	// a nil handle and a successful open breaks before it; the handle is
	// closed after the loop.
	src = `package example

import (
	"errors"
	"os"
)

func replace(path string) error {
	var f *os.File
	for i := 0; ; i++ {
		var err error
		if f, err = os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600); err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || i == 99 {
			return err
		}
	}
	cerr := f.Close()
	_ = cerr
	return nil
}
`
	fileCloseGuardTestRequireCount(t, "compound errors.Is retry guard", src, 0)
}

func TestFileCloseGuardClosureReturnDoesNotDuplicateOuter(t *testing.T) {
	src := `package example

import "os"

func f(path string) error {
	fh, _ := os.Open(path)
	defer fh.Close()
	err := func() error { return fh.Sync() }()
	if err != nil {
		return err
	}
	return nil
}
`
	fileCloseGuardTestRequireCount(t, "closure return expression", src, 0)
}

func TestFileCloseGuardRangeOrderAndAssign(t *testing.T) {
	// Range expression is scanned before key/value declaration; string ranges
	// carry no file handle and must not produce findings.
	src := `package example

func f(m map[string]int, items []string) {
	for k, v := range m {
		_ = k
		_ = v
	}
	for _, item := range items {
		_ = item
	}
}
`
	fileCloseGuardTestRequireCount(t, "range over strings", src, 0)

	// Assignment form reuses existing variables; it must not crash and must
	// not treat the new range vars as file handles.
	src = `package example

func f() {
	var k, v string
	m := map[string]string{"a": "b"}
	for k, v = range m {
		_ = k
		_ = v
	}
}
`
	fileCloseGuardTestRequireCount(t, "range assignment form", src, 0)
}

func TestFileCloseGuardNestedCalls(t *testing.T) {
	// Producer nested inside a non-owning stdlib call is unnamed and leaks.
	src := `package example

import (
	"io"
	"os"
)

func f(path string) {
	b, _ := io.ReadAll(os.Open(path))
	_ = b
}
`
	fileCloseGuardTestRequireCount(t, "nested producer in arg", src, 1)

	// Producer nested as a call receiver is still tracked.
	src = `package example

import "os"

func f(path string) string {
	return os.Open(path).Name()
}
`
	fileCloseGuardTestRequireCount(t, "nested producer receiver", src, 1)
}

func TestFileCloseGuardBlankProducerResult(t *testing.T) {
	// The file result position is discarded: impossible to close.
	src := `package example

import "os"

func f(path string) {
	_, err := os.Open(path)
	_ = err
}
`
	fileCloseGuardTestRequireCount(t, "blank file result", src, 1)

	// `_ = existingHandle` after a deferred close is not a new discard.
	src = `package example

import "os"

func f(path string) {
	fh, _ := os.Open(path)
	defer fh.Close()
	_ = fh
}
`
	fileCloseGuardTestRequireCount(t, "read blank after defer", src, 0)
}

func TestFileCloseGuardBaselineDelta(t *testing.T) {
	prev := map[string]int{"a.go": 2, "b.go": 1}

	// Equal counts or decreases pass.
	shrinking := EvaluateBaselineDelta(prev, map[string]int{"a.go": 1, "b.go": 1})
	if len(shrinking) != 0 {
		t.Fatalf("equal/shrink-only should pass, got %v", shrinking)
	}

	// Raising an existing entry is rejected.
	rising := EvaluateBaselineDelta(prev, map[string]int{"a.go": 3, "b.go": 1})
	if len(rising) != 1 || !strings.Contains(rising[0], "a.go") {
		t.Fatalf("rise must be rejected, got %v", rising)
	}

	// Adding a positive new entry is rejected too (prev count is zero).
	newEntry := EvaluateBaselineDelta(prev, map[string]int{"a.go": 2, "c.go": 1})
	if len(newEntry) != 1 || !strings.Contains(newEntry[0], "c.go") {
		t.Fatalf("new positive entry must be rejected, got %v", newEntry)
	}
}

func TestFileCloseGuardRepoRoot(t *testing.T) {
	root := FileCloseGuardRepoRoot()
	if !fileCloseGuardIsRepoRoot(root) {
		t.Fatalf("repo root %q does not contain extensions/ and tools/httpguard", root)
	}
}

// TestExtensionsNoNewUnclosedFiles scans the real extensions/ tree and enforces
// the shrink-only baseline. Set UPDATE_FILECLOSEGUARD_BASELINE=1 to regenerate
// it; raising an existing count or adding an entry is refused.
func TestExtensionsNoNewUnclosedFiles(t *testing.T) {
	repoRoot := FileCloseGuardRepoRoot()
	findings, checked, err := FileCloseGuardScanExtensionsDir(repoRoot)
	if err != nil {
		t.Fatalf("FileCloseGuardScanExtensionsDir: %v", err)
	}
	if checked == 0 {
		t.Fatal("no Go files under extensions/ were checked")
	}

	baselinePath := filepath.Join(repoRoot, "tools", "httpguard", FileCloseGuardBaselineFilename)
	actual := FileCloseGuardCountByFile(findings)

	var baseline FileCloseGuardBaseline
	if os.Getenv("UPDATE_FILECLOSEGUARD_BASELINE") == "1" {
		if prev, perr := fileCloseGuardLoadBaselineAtPath(baselinePath); perr == nil {
			if problems := EvaluateBaselineDelta(prev.Files, actual); len(problems) > 0 {
				for _, problem := range problems {
					t.Errorf("refusing to raise baseline: %s", problem)
				}
				t.Fatal("baseline update refused; fix the new leak instead")
			}
			baseline.Description = prev.Description
		} else {
			baseline.Description = FileCloseGuardBaselineDescription
		}
		baseline.Files = actual
		raw, err := json.MarshalIndent(baseline, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(baselinePath, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote baseline %s with %d file(s)", baselinePath, len(actual))
		return
	}

	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatalf("read %s: %v (run UPDATE_FILECLOSEGUARD_BASELINE=1 after triage)", baselinePath, err)
	}
	if err := json.Unmarshal(raw, &baseline); err != nil {
		t.Fatalf("parse baseline: %v", err)
	}
	if baseline.Files == nil {
		baseline.Files = map[string]int{}
	}

	t.Logf("checked %d non-test Go files: %d finding(s) across %d file(s)", checked, len(findings), len(actual))

	for file, limit := range baseline.Files {
		if actual[file] == 0 {
			t.Errorf("stale baseline entry %q (%d) has no findings; remove it from %s", file, limit, FileCloseGuardBaselineFilename)
		}
	}

	problems, _ := FileCloseGuardEvaluateBaseline(findings, baseline.Files)
	for _, problem := range problems {
		t.Error(problem)
	}

	// Shrink-only comparison against the baseline at the base revision.
	if prev, ok := fileCloseGuardLoadBaselineAtBase(t, repoRoot); ok {
		for _, problem := range EvaluateBaselineDelta(prev.Files, baseline.Files) {
			t.Error(problem)
		}
	}
}

func fileCloseGuardLoadBaselineAtPath(path string) (FileCloseGuardBaseline, error) {
	var b FileCloseGuardBaseline
	raw, err := os.ReadFile(path)
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, err
	}
	if b.Files == nil {
		b.Files = map[string]int{}
	}
	return b, nil
}

func fileCloseGuardLoadBaselineAtBase(t *testing.T, repoRoot string) (FileCloseGuardBaseline, bool) {
	t.Helper()
	baseRef := strings.TrimSpace(os.Getenv("CI_BASE_SHA"))
	if baseRef == "" {
		return FileCloseGuardBaseline{}, false
	}
	cmd := exec.Command("git", "-C", repoRoot, "show", baseRef+":"+FileCloseGuardBaselinePath)
	out, err := cmd.Output()
	if err != nil {
		return FileCloseGuardBaseline{}, false
	}
	var b FileCloseGuardBaseline
	if err := json.Unmarshal(out, &b); err != nil {
		t.Fatalf("parse base baseline at %s: %v", baseRef, err)
	}
	if b.Files == nil {
		b.Files = map[string]int{}
	}
	return b, true
}
