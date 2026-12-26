package httpguard

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// timerGuardScan parses one snippet and returns its findings.
func timerGuardScan(t *testing.T, src string) []Finding {
	t.Helper()
	findings, err := ScanTimerGuardFile("example.go", []byte(src))
	if err != nil {
		t.Fatalf("ScanTimerGuardFile: %v\n%s", err, src)
	}
	return findings
}

func timerGuardCountKind(findings []Finding, kind FindingKind) int {
	n := 0
	for _, f := range findings {
		if f.Kind == kind {
			n++
		}
	}
	return n
}

// TestTimerGuardTimeAfterPlacement covers the loop-depth and scope rules for
// time.After: only calls textually inside a loop body are reported, a closure
// resets loop depth, and an outer loop never taints closure code.
func TestTimerGuardTimeAfterPlacement(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want int
	}{
		{
			name: "single select outside loop is allowed",
			src: `package p
import "time"
func f() {
	select {
	case <-time.After(time.Second):
	}
}
`,
			want: 0,
		},
		{
			name: "select inside for loop is reported",
			src: `package p
import "time"
func f() {
	for {
		select {
		case <-time.After(time.Second):
		}
	}
}
`,
			want: 1,
		},
		{
			name: "direct After in for body is reported",
			src: `package p
import "time"
func f() {
	for time.Now().Before(time.Now()) {
		_ = time.After(time.Second)
	}
}
`,
			want: 1,
		},
		{
			name: "After in range body is reported",
			src: `package p
import "time"
func f(ch chan int) {
	for range ch {
		_ = time.After(time.Second)
	}
}
`,
			want: 1,
		},
		{
			name: "closure inside outer loop has independent depth",
			src: `package p
import "time"
func f() {
	for {
		go func() {
			select {
			case <-time.After(time.Second):
			}
		}()
	}
}
`,
			want: 0,
		},
		{
			name: "closure with its own loop is reported",
			src: `package p
import "time"
func f() {
	for {
		go func() {
			for {
				_ = time.After(time.Second)
			}
		}()
	}
}
`,
			want: 1,
		},
		{
			name: "loop inside switch case is reported",
			src: `package p
import "time"
func f(n int) {
	switch n {
	case 1:
		for {
			_ = time.After(time.Second)
		}
	}
}
`,
			want: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := timerGuardScan(t, tc.src)
			got := timerGuardCountKind(findings, TimerGuardKindTimerAfterInLoop)
			if got != tc.want {
				t.Fatalf("wanted %d loop After finding(s), got %d: %v", tc.want, got, findings)
			}
		})
	}
}

// TestTimerGuardTimeImportResolution ensures only the real stdlib time package
// (under its import name or alias) is tracked, and local shadowing is honored.
func TestTimerGuardTimeImportResolution(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want int
	}{
		{
			name: "aliased import tm",
			src: `package p
import tm "time"
func f() {
	for {
		_ = tm.After(tm.Second)
	}
}
`,
			want: 1,
		},
		{
			name: "local variable named time shadows package",
			src: `package p
import "time"
func f() {
	time := 1
	_ = time.After(time.Second)
}
`,
			want: 0,
		},
		{
			name: "parameter named time shadows package",
			src: `package p
import "time"
func f(time int) {
	_ = time.After(time.Second)
}
`,
			want: 0,
		},
		{
			name: "local shadow inside nested block",
			src: `package p
import "time"
func f() {
	{
		time := 1
		_ = time.After(time.Second)
	}
	_ = time.Second
}
`,
			want: 0,
		},
		{
			name: "dot import tracked",
			src: `package p
import . "time"
func f() {
	for {
		_ = After(Second)
	}
}
`,
			want: 1,
		},
		{
			name: "unrelated package selector not tracked",
			src: `package p
import "time"
func f() {
	clock := struct{ After func() }{}
	clock.After()
}
`,
			want: 0,
		},
		{
			name: "no time import means no findings",
			src: `package p
func f() {
	for {
		_ = time.After(1)
	}
}
`,
			want: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := timerGuardScan(t, tc.src)
			if len(findings) != tc.want {
				t.Fatalf("wanted %d finding(s), got %d: %v", tc.want, len(findings), findings)
			}
		})
	}
}

// TestTimerGuardTickAlwaysReported covers time.Tick, which can never be
// stopped, in any non-test function body.
func TestTimerGuardTickAlwaysReported(t *testing.T) {
	src := `package p
import "time"
func f() {
	_ = time.Tick(time.Second)
}
`
	findings := timerGuardScan(t, src)
	if got := timerGuardCountKind(findings, TimerGuardKindTimerTick); got != 1 {
		t.Fatalf("wanted 1 Tick finding, got %d: %v", got, findings)
	}

	shadowed := `package p
import "time"
func f(time int) {
	_ = time.Tick(time.Second)
}
`
	if findings := timerGuardScan(t, shadowed); len(findings) != 0 {
		t.Fatalf("shadowed Tick must not be reported: %v", findings)
	}
}

// TestTimerGuardNewTimerLifecycle covers Stop, aliases, shadowing, reassignment
// and the several ownership-transfer forms.
func TestTimerGuardNewTimerLifecycle(t *testing.T) {
	leakCases := []struct {
		name string
		src  string
	}{
		{"bare ticker", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	_ = t
}`},
		{"bare timer", `package p
import "time"
func f() {
	t := time.NewTimer(time.Second)
	_ = t
}`},
		{"anonymous direct channel range", `package p
import "time"
func f() {
	for range time.NewTicker(time.Second).C {
	}
}`},
		{"timer channel only used", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	ch := t.C
	for range ch {
	}
}`},
		{"shadowed inner timer leaks", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	t.Stop()
	{
		t := time.NewTimer(time.Second)
		_ = t
	}
}`},
	}
	for _, tc := range leakCases {
		t.Run("leak/"+tc.name, func(t *testing.T) {
			findings := timerGuardScan(t, tc.src)
			if got := timerGuardCountKind(findings, TimerGuardKindTimerUnstopped); got != 1 {
				t.Fatalf("wanted 1 unstopped finding, got %d: %v", got, findings)
			}
		})
	}

	safeCases := []struct {
		name string
		src  string
	}{
		{"defer stop", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
}`},
		{"direct stop", `package p
import "time"
func f() {
	t := time.NewTimer(time.Second)
	t.Stop()
}`},
		{"alias deferred stop", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	u := t
	defer u.Stop()
}`},
		{"direct constructor stop", `package p
import "time"
func f() {
	defer time.NewTicker(time.Second).Stop()
}`},
		{"stop inside deferred closure", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	defer func() { t.Stop() }()
}`},
		{"stop before branch assignment", `package p
import (
	"context"
	"time"
)
func f(ctx context.Context, notify chan struct{}) {
	var timer *time.Timer
	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-notify:
			if timer == nil {
				timer = time.NewTimer(time.Second)
				_ = timer.C
			}
		}
	}
}`},
		{"stop helper closure defined before assignment", `package p
import "time"
func f() {
	var timer *time.Timer
	stop := func() {
		if timer != nil {
			timer.Stop()
		}
	}
	defer stop()
	timer = time.NewTimer(time.Second)
}`},
		{"direct return constructor", `package p
import "time"
func f() *time.Ticker {
	return time.NewTicker(time.Second)
}`},
		{"return variable", `package p
import "time"
func f() *time.Ticker {
	t := time.NewTicker(time.Second)
	return t
}`},
		{"passed to function", `package p
import "time"
func sink(t *time.Ticker) { _ = t }
func f() {
	t := time.NewTicker(time.Second)
	sink(t)
}`},
		{"stored in struct field", `package p
import "time"
type H struct{ t *time.Ticker }
func f(h *H) {
	t := time.NewTicker(time.Second)
	h.t = t
}`},
		{"stored in map", `package p
import "time"
func f(m map[string]*time.Ticker) {
	t := time.NewTicker(time.Second)
	m["k"] = t
}`},
		{"stored in slice", `package p
import "time"
func f(a []*time.Ticker) {
	t := time.NewTicker(time.Second)
	a[0] = t
}`},
		{"assigned to package level variable", `package p
import "time"
var global *time.Ticker
func f() {
	t := time.NewTicker(time.Second)
	global = t
}`},
		{"shadow block both stopped", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	{
		u := time.NewTimer(time.Second)
		defer u.Stop()
	}
}`},
		{"reassignment followed by stop", `package p
import "time"
func f() {
	t := time.NewTicker(time.Second)
	t = time.NewTicker(time.Second)
	defer t.Stop()
}`},
	}
	for _, tc := range safeCases {
		t.Run("safe/"+tc.name, func(t *testing.T) {
			findings := timerGuardScan(t, tc.src)
			if len(findings) != 0 {
				t.Fatalf("expected no findings, got %v", findings)
			}
		})
	}
}

// TestExtensionsNoNewTimerLeaks scans the real extensions/ tree and enforces
// the shrink-only timer_leak_baseline.json. Set UPDATE_TIMERGUARD_BASELINE=1 to
// regenerate it; new files and raised counts are refused.
func TestExtensionsNoNewTimerLeaks(t *testing.T) {
	repoRoot := TimerGuardFindRepoRoot()
	findings, checked, err := ScanTimerGuardExtensionsDir(repoRoot)
	if err != nil {
		t.Fatalf("ScanTimerGuardExtensionsDir: %v", err)
	}
	if checked == 0 {
		t.Fatal("no Go files under extensions/ were checked")
	}

	var baseline Baseline
	if os.Getenv("UPDATE_TIMERGUARD_BASELINE") == "1" {
		actual := CountByFile(findings)
		baseline = Baseline{Description: timerGuardBaselineDescription, Files: actual}
		if prev, err := LoadBaseline(TimerGuardBaselineFilename); err == nil {
			// Shrink-only update: refuse new entries or raised counts.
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
		if err := os.WriteFile(TimerGuardBaselineFilename, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		baseline, err = LoadBaseline(TimerGuardBaselineFilename)
		if err != nil {
			t.Fatalf("LoadBaseline: %v", err)
		}
	}

	t.Logf("checked %d non-test Go files under extensions/: %d timer finding(s) across %d file(s)",
		checked, len(findings), len(CountByFile(findings)))

	if prev, ok := timerGuardLoadBaselineAtBase(t, repoRoot); ok {
		for _, problem := range EvaluateBaselineDelta(prev.Files, baseline.Files) {
			t.Error(problem)
		}
	}

	for _, problem := range EvaluateTimerGuardBaseline(findings, baseline.Files) {
		t.Error(problem)
	}
}

func timerGuardLoadBaselineAtBase(t *testing.T, repoRoot string) (Baseline, bool) {
	t.Helper()
	baseRef := strings.TrimSpace(os.Getenv("CI_BASE_SHA"))
	if baseRef == "" {
		return Baseline{}, false
	}
	cmd := exec.Command("git", "-C", repoRoot, "show", baseRef+":"+TimerGuardBaselinePath)
	out, err := cmd.Output()
	if err != nil {
		// The baseline did not exist at baseRef (the PR introducing it).
		return Baseline{}, false
	}
	var b Baseline
	if err := json.Unmarshal(out, &b); err != nil {
		t.Fatalf("parse base baseline at %s: %v", baseRef, err)
	}
	if b.Files == nil {
		b.Files = map[string]int{}
	}
	return b, true
}

// TestTimerGuardBaselineRatchet verifies over-baseline failures, the
// tighten-on-improvement signal, and the shrink-only delta rule.
func TestTimerGuardBaselineRatchet(t *testing.T) {
	findings := []Finding{
		{File: "extensions/a.go", Line: 10, Kind: TimerGuardKindTimerAfterInLoop},
		{File: "extensions/a.go", Line: 11, Kind: TimerGuardKindTimerAfterInLoop},
		{File: "extensions/b.go", Line: 5, Kind: TimerGuardKindTimerUnstopped},
	}

	// a.go has 2 findings but baseline allows 1 -> blocking problem.
	problems := EvaluateTimerGuardBaseline(findings, map[string]int{
		"extensions/a.go": 1,
		"extensions/b.go": 1,
	})
	if len(problems) == 0 {
		t.Fatal("expected over-baseline problem for a.go")
	}

	// Exact baseline is clean.
	if problems := EvaluateTimerGuardBaseline(findings, map[string]int{
		"extensions/a.go": 2,
		"extensions/b.go": 1,
	}); len(problems) != 0 {
		t.Fatalf("expected no problems at exact baseline, got %v", problems)
	}

	// A file improved below baseline must ask for tightening.
	problems = EvaluateTimerGuardBaseline(findings, map[string]int{
		"extensions/a.go": 3,
		"extensions/b.go": 1,
	})
	if len(problems) != 1 || !strings.Contains(problems[0], "improved below baseline") {
		t.Fatalf("expected one improvement problem for a.go, got %v", problems)
	}

	// Delta ratchet: counts may not rise, and removed entries are allowed.
	prev := map[string]int{"extensions/a.go": 2, "extensions/b.go": 1}
	next := map[string]int{"extensions/a.go": 3}
	if delta := EvaluateBaselineDelta(prev, next); len(delta) != 1 {
		t.Fatalf("expected one rise violation, got %v", delta)
	}
	next = map[string]int{"extensions/a.go": 1}
	if delta := EvaluateBaselineDelta(prev, next); len(delta) != 0 {
		t.Fatalf("shrinking must be allowed, got %v", delta)
	}

	// The repo-root locator works from the package test working directory.
	root := TimerGuardFindRepoRoot()
	if _, err := os.Stat(filepath.Join(root, "extensions")); err != nil {
		t.Fatalf("TimerGuardFindRepoRoot returned %q without extensions/: %v", root, err)
	}
}
