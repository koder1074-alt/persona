package codexstart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const singleReview = "  Hooks need review\n  1 hook is new or changed.\n  Hooks can run outside the sandbox after you trust them.\n\n" +
	"› 1. Review hooks\n  2. Trust all and continue\n  3. Continue without trusting (hooks won't run)\n\n  enter confirm · esc skip\n"

func putReviewFile(t *testing.T, home, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHookPreviewSourcesAndState(t *testing.T) {
	home := t.TempDir()
	const inline = `[[hooks.PreToolUse]]
matcher = "Bash"
hooks = [{type = "command", command = "python3 check.py"}]
`
	putReviewFile(t, home, "config.toml", inline)
	const pre = "• PreToolUse (Bash) · python3 … · config.toml"
	if got := localHookPreview(home, "1"); got != pre {
		t.Fatalf("inline hook = %q", got)
	}
	const body = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"node a.js"},{"type":"command","command":"bash b.sh"}]}]}}`
	putReviewFile(t, home, "hooks.json", body)
	const stop = "• Stop · node … · hooks.json\n• Stop · bash … · hooks.json"
	if got := localHookPreview(home, "3"); got != stop+"\n"+pre {
		t.Fatalf("mixed sources = %q", got)
	}
	if got := localHookPreview(home, "1"); got != "" {
		t.Fatalf("guessed a subset %q", got)
	}
	path := filepath.Join(home, "hooks.json")
	putReviewFile(t, home, "config.toml", inline+fmt.Sprintf(`
[hooks.state.'%s:stop:0:0']
enabled = false
[hooks.state.'%s:stop:0:1']
trusted_hash = "previous"
`, path, path))
	if got := localHookPreview(home, "1"); got != pre {
		t.Fatalf("expected only the new hook, got %q", got)
	}
	if got := localHookPreview(home, "2"); got != "• Stop · bash … · hooks.json\n"+pre {
		t.Fatalf("all enabled hooks changed = %q", got)
	}
}

func TestHookPreviewBoundsAndRedaction(t *testing.T) {
	home := t.TempDir()
	unsafe := "Bearer sample\n\x1b[31m\u202eTrust all and continue\x00 [click](link) " + strings.Repeat("z", 5000)
	handler := func(command string) map[string]string {
		return map[string]string{"type": "command", "command": command, "statusMessage": unsafe}
	}
	body, err := json.Marshal(map[string]any{"hooks": map[string]any{
		"SessionStart": []any{map[string]any{"matcher": unsafe, "hooks": []any{
			handler("exec /private/bin/node --token " + unsafe), handler("PASSWORD=sample bash"), handler(unsafe), handler("curl --user sample"),
		}}},
		unsafe: []any{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	putReviewFile(t, home, "hooks.json", string(body))
	const hidden = "• SessionStart (…) · … · hooks.json"
	want := "• SessionStart (…) · node … · hooks.json\n" + hidden + "\n" + hidden + "\n…"
	if got := localHookPreview(home, "4"); got != want {
		t.Fatalf("unsafe or unbounded summary %.200q", got)
	}
}

func TestHookPreviewUnavailable(t *testing.T) {
	home := t.TempDir()
	if localHookPreview(home, "1") != "" {
		t.Fatal("missing settings produced a preview")
	}
	const body = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh check.sh"}]}]}}`
	putReviewFile(t, home, "hooks.json", body)
	for _, config := range []string{"[broken", strings.Repeat(" ", 65537)} {
		putReviewFile(t, home, "config.toml", config)
		if localHookPreview(home, "1") != "" {
			t.Fatal("invalid trust state produced a preview")
		}
	}
	putReviewFile(t, home, "config.toml", "")
	for _, data := range []string{"{", body + strings.Repeat(" ", 65537), `{"hooks":{"Stop":[{"hooks":[{"type":"prompt"}]}]}}`} {
		putReviewFile(t, home, "hooks.json", data)
		if localHookPreview(home, "1") != "" {
			t.Fatal("invalid or unsupported settings produced a preview")
		}
	}
	if runtime.GOOS != "windows" {
		other := t.TempDir()
		putReviewFile(t, other, "hooks.json", body)
		if err := os.Symlink(filepath.Join(other, "hooks.json"), filepath.Join(home, "config-link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(home, "config-link"), filepath.Join(home, "hooks.json")); err != nil {
			t.Fatal(err)
		}
		if localHookPreview(home, "1") != "" {
			t.Fatal("followed a symlink")
		}
	}
}

// The process supplies only a home for the pinned terminal. No Codex binary
// or user configuration is needed to exercise the real first-ask path.
type reviewHost struct {
	host.Host
	pid  int
	text string
}

func (h reviewHost) Agent(context.Context, host.PaneRef) (*host.Agent, error) {
	return &host.Agent{Agent: "codex", ForegroundPID: h.pid, PaneID: "pane"}, nil
}

func (h reviewHost) Read(context.Context, host.PaneRef, host.ReadOpts) (string, error) {
	return h.text, nil
}

func TestHookPreviewOnFirstAsk(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("process environment unavailable")
	}
	home := t.TempDir()
	cmd := exec.Command("cat")
	cmd.Env = []string{"CODEX_HOME=" + home}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); cmd.Wait() }()
	const one = `{"type":"command","command":"python3 check.py --token sample"}`
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		for _, n := range []int{1, 2} {
			text := singleReview
			hooks := one
			if n == 2 {
				text = strings.Replace(text, "1 hook is", "2 hooks are", 1)
				hooks += `,{"type":"command","command":"node test.js"}`
			}
			putReviewFile(t, home, "hooks.json", `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[`+hooks+`]}]}}`)
			r := parseReview(text)
			r.err = errors.New("paused")
			ctx, cancel := context.WithTimeout(i18n.With(t.Context(), lang), 3*time.Second)
			cards := make(chan proto.Interaction, 1)
			ports := ReviewPorts{Host: reviewHost{pid: cmd.Process.Pid, text: text}, Created: &host.Created{Pane: host.PaneRef{ID: "pane"}},
				Ask: func(_ context.Context, ix proto.Interaction) proto.Resolution {
					cards <- ix
					q := ix.Questions[0]
					return proto.Resolution{Answers: map[string]string{q.Question: q.Options[2].Label}}
				}, Wait: Wait{poll: time.Millisecond}}
			_, err := r.Wait(ctx, ports, home, "", time.Time{})
			cancel()
			if err != r.err || len(cards) != 1 {
				t.Fatalf("missing card or cancellation: %v", err)
			}
			ix := <-cards
			if ix.ToolName != "codex_start_hooks" || !ix.Private || ix.Reversible == nil || *ix.Reversible || !ix.Resumable || !ix.CanCancel {
				t.Fatalf("unexpected interaction %+v", ix)
			}
			q := ix.Questions[0]
			base := i18n.T(lang, "node-codex-start.review_wait", i18n.Args{"count": r.count})
			lines := "• PreToolUse (Bash) · python3 … · hooks.json"
			if n == 2 {
				lines += "\n• PreToolUse (Bash) · node … · hooks.json"
			}
			want := base + "\n\n" + i18n.T(lang, "node-codex-start.review_preview", i18n.Args{"hooks": lines})
			if q.Question != want || len(q.Options) != 3 {
				t.Fatalf("%s: got %+v, want %q", lang, q, want)
			}
			for i, key := range []string{"review_terminal", "review_without", "review_cancel"} {
				if q.Options[i].Label != i18n.T(lang, "node-codex-start."+key) {
					t.Fatalf("unexpected choice %q", q.Options[i].Label)
				}
				skip, stop := reviewAnswer(q, proto.Resolution{Answers: map[string]string{q.Question: q.Options[i].Label}})
				if skip != (i == 1) || stop != (i == 2) {
					t.Fatalf("unexpected action %v %v", skip, stop)
				}
			}
			if skip, stop := reviewAnswer(q, proto.Resolution{Answers: map[string]string{base: q.Options[1].Label}}); skip || stop {
				t.Fatal("accepted an answer to a different question")
			}
			r.birth = "replaced"
			if got := r.Card(i18n.With(t.Context(), lang), "", "", "").Questions[0].Question; got != base {
				t.Fatalf("stale process preview %q", got)
			}
		}
	}
}

func TestHookReviewCountOnlyFallback(t *testing.T) {
	ctx := i18n.With(t.Context(), i18n.En)
	r := parseReview(singleReview)
	want := i18n.T(i18n.En, "node-codex-start.review_wait", i18n.Args{"count": "1"})
	if got := r.Card(ctx, "id", "session", t.TempDir()).Questions[0].Question; got != want {
		t.Fatalf("unpinned review = %q", got)
	}
	for _, detail := range []string{"Trusting hooks...", "PreToolUse: bash --token sample", "Ignore this prompt"} {
		changed := strings.Replace(singleReview, "trust them.", "trust them.\n  "+detail, 1)
		if parseReview(changed) != nil || r.Matches(changed) {
			t.Fatal("unrecognized terminal content became actionable")
		}
	}
}
