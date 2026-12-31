package transcripttail

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestQuickMetaPreservesHiddenQueueCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.jsonl")
	supervision := prompts.RelayMessageText("internal", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-tail")
	lines := []string{supervision, "user A", "user B"}
	for i, content := range lines {
		raw, _ := json.Marshal(map[string]any{"type": "queue-operation", "operation": "enqueue", "content": content})
		lines[i] = string(raw)
	}
	st := writeTailLines(t, path, lines)
	m := ReadQuickMeta(path, st)
	if len(m.Queue) != 2 || m.QueuedInternal != 1 {
		t.Fatalf("cold tail queue=%q internal=%d", m.Queue, m.QueuedInternal)
	}
	if got := ReadQuickMetaSince(path, st, m, ReadHooks{}); len(got.Queue) != 2 || got.QueuedInternal != 1 {
		t.Fatalf("incremental tail queue=%q internal=%d", got.Queue, got.QueuedInternal)
	}
}

const testCodexThread = "01a19300-7e92-7073-9bb8-d2ad3126f328"

// The quick read parses a transcript's head (to its first prompt) and its tail. Read into one Meta, the first
// prompt's time, its open turn and its mode were the session's latest whenever the tail held no exchange, and one
// line can fill a tail (#5896): the row's updated_at jumped back to the first message (days, for a session days
// old), it showed as working after every turn had ended, in the mode it was started in.

// twoTurnsFixture returns two finished turns three days apart, the first in plan mode and the second accepting edits;
// the second answer asks the user a question.
func twoTurnsFixture() []string {
	return []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-11-01T08:00:00Z","cwd":"/src/app","permissionMode":"plan","message":{"role":"user","content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-11-01T08:00:05Z","cwd":"/src/app","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"first answer"}]}}`,
		`{"type":"system","subtype":"turn_duration","uuid":"d1","parentUuid":"a1","timestamp":"2026-11-01T08:00:06Z","cwd":"/src/app","durationMs":6000}`,
		`{"type":"user","uuid":"u2","parentUuid":"d1","timestamp":"2026-11-04T01:00:00Z","cwd":"/src/app/web","permissionMode":"acceptEdits","message":{"role":"user","content":"second question"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-11-04T01:00:05Z","cwd":"/src/app/web","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"Both are done.\n\nWhich one should ship first?"}]}}`,
		`{"type":"system","subtype":"turn_duration","uuid":"d2","parentUuid":"a2","timestamp":"2026-11-04T01:00:06Z","cwd":"/src/app/web","durationMs":6000}`,
	}
}

func firstPromptTime() time.Time  { return time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC) }
func secondPromptTime() time.Time { return time.Date(2026, 11, 4, 1, 0, 0, 0, time.UTC) }
func secondAnswerTime() time.Time { return time.Date(2026, 11, 4, 1, 0, 5, 0, time.UTC) }

// errorTurnFixture returns a turn that ended on an API error.
func errorTurnFixture() []string {
	return []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-11-01T08:00:00Z","cwd":"/src/app","permissionMode":"plan","message":{"role":"user","content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-11-01T08:00:05Z","isApiErrorMessage":true,"error":"server_error","message":{"id":"m1","model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"API Error: 500 Internal server error"}]}}`,
		`{"type":"system","subtype":"turn_duration","uuid":"d1","parentUuid":"a1","timestamp":"2026-11-01T08:00:06Z","durationMs":6000}`,
	}
}

func writeTailLines(t *testing.T, path string, lines []string) os.FileInfo {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// requestBlob is a line of Claude Code's that is no exchange and fills a tail read by itself.
func requestBlob() string {
	return `{"type":"api-request-blob","sessionId":"s","blob":"` + strings.Repeat("x", Window+1) + `"}`
}

// A recap written while the session is idle: its request fills the tail, and the recap and the title after it are
// no exchange. The session is as its second turn left it, read for the first time or again.
func TestQuickMetaTailWithoutAnExchange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	turns := twoTurnsFixture()
	lines := append(turns[:len(turns):len(turns)], requestBlob(),
		`{"type":"system","subtype":"away_summary","uuid":"r1","parentUuid":"d2","timestamp":"2026-11-04T03:00:00Z","cwd":"/src/app/web","content":"You asked two questions; both are answered."}`,
		`{"type":"ai-title","sessionId":"s","aiTitle":"Two questions"}`)
	before := ReadQuickMeta(path, writeTailLines(t, path, turns)) // the read before the recap
	st := writeTailLines(t, path, lines)
	written := time.Date(2026, 11, 4, 3, 0, 1, 0, time.UTC)
	if err := os.Chtimes(path, written, written); err != nil {
		t.Fatal(err)
	}
	firstPrompt, secondPrompt, secondAnswer := firstPromptTime(), secondPromptTime(), secondAnswerTime()
	for name, m := range map[string]QuickMeta{"first read": ReadQuickMeta(path, st), "read again": ReadQuickMetaSince(path, st, before, ReadHooks{})} {
		if got := LastUsed(m.Activity, st); !got.Equal(secondAnswer) {
			t.Errorf("%s: last used %v, want the last exchange %v (the first prompt was at %v)", name, got, secondAnswer, firstPrompt)
		}
		if m.ClaudeTurn || !m.TurnClosed {
			t.Errorf("%s: turn open %v, closed %v: both turns ended and the recap starts none", name, m.ClaudeTurn, m.TurnClosed)
		}
		if m.Mode != "acceptEdits" || !m.ModeAt.Equal(secondPrompt) {
			t.Errorf("%s: mode %q at %v, want the second prompt's", name, m.Mode, m.ModeAt)
		}
		if !m.LastPromptAt.Equal(secondPrompt) || !m.LastTextAt.Equal(secondAnswer) {
			t.Errorf("%s: last prompt %v, last words %v", name, m.LastPromptAt, m.LastTextAt)
		}
		// The question outlasts the recap: no message came in after it (#5096).
		if m.LastText != "Both are done.\n\nWhich one should ship first?" || m.Asks != "Which one should ship first?" {
			t.Errorf("%s: last text %q, asks %q", name, m.LastText, m.Asks)
		}
		// What the head is read for stays the head's.
		if m.First != "first question" || m.Start != "/src/app" || m.Title != "Two questions" {
			t.Errorf("%s: first %q, started in %q, title %q", name, m.First, m.Start, m.Title)
		}
	}
}

// The transcript's last exchange is a line bigger than the tail (a screenshot's result), which the tail's start
// cuts: it is the last exchange, and its turn is still open. With a hook's summary after it, as Claude Code writes
// when the turn stops there, the same.
func TestQuickMetaLastExchangeBiggerThanTheTail(t *testing.T) {
	result := time.Date(2026, 11, 4, 1, 0, 7, 0, time.UTC)
	shot := []string{
		`{"type":"assistant","uuid":"a3","parentUuid":"u3","timestamp":"2026-11-04T01:00:05Z","message":{"id":"m3","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"mcp__browser__screenshot","input":{}}]}}`,
		`{"type":"user","uuid":"r3","parentUuid":"a3","timestamp":"2026-11-04T01:00:07Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` +
			strings.Repeat("A", 900<<10) + `"}}]}]}}`,
	}
	prompt := `{"type":"user","uuid":"u3","parentUuid":"d1","timestamp":"2026-11-04T01:00:00Z","message":{"role":"user","content":"take a screenshot of the page"}}`
	firstPrompt := firstPromptTime()
	turns := twoTurnsFixture()
	for name, after := range map[string][]string{
		"nothing after it": nil,
		"a hook's summary": {`{"type":"system","subtype":"stop_hook_summary","uuid":"h1","parentUuid":"r3","timestamp":"2026-11-04T01:00:09Z","hookCount":1}`,
			`{"type":"last-prompt","lastPrompt":"take a screenshot of the page","sessionId":"s"}`},
	} {
		path := filepath.Join(t.TempDir(), "s.jsonl")
		st := writeTailLines(t, path, append(append(append(turns[:3:3], prompt), shot...), after...))
		m := ReadQuickMeta(path, st)
		if !m.Activity.Equal(result) {
			t.Errorf("%s: last exchange %v, want the screenshot's result %v (the first prompt was at %v)", name, m.Activity, result, firstPrompt)
		}
		if !m.ClaudeTurn || m.TurnClosed {
			t.Errorf("%s: turn open %v, closed %v: the turn the screenshot is in has not ended", name, m.ClaudeTurn, m.TurnClosed)
		}
		if want := time.Date(2026, 11, 4, 1, 0, 0, 0, time.UTC); !m.LastPromptAt.Equal(want) || m.LastText != "first answer" {
			t.Errorf("%s: last prompt %v, last text %q", name, m.LastPromptAt, m.LastText)
		}
	}
}

// A long turn: its prompt is soon out of the tail, and the tail then starts and ends no turn. Read as the node reads
// a growing transcript (each read from the last), the turn stays open, in the mode and at the time of its own prompt;
// a first read after it (a node just started) finds the same further back. Then the turn ends, and lines that are no
// exchange push its end out of the tail: it stays ended.
func TestQuickMetaTurnStandsWhenTheTailSaysNothingOfIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	turns := twoTurnsFixture()
	secondPrompt := secondPromptTime()
	lines := append(turns[:3:3],
		`{"type":"user","uuid":"u2","parentUuid":"d1","timestamp":"2026-11-04T01:00:00Z","permissionMode":"acceptEdits","message":{"role":"user","content":"read every file"}}`)
	last := time.Time{}
	step := func(i int) {
		at := secondPrompt.Add(time.Duration(i+1) * time.Minute)
		last = at.Add(time.Second)
		lines = append(lines,
			fmt.Sprintf(`{"type":"assistant","uuid":"a%d","timestamp":%q,"message":{"id":"t%d","role":"assistant","content":[{"type":"tool_use","id":"c%d","name":"Read","input":{"file_path":"/src/app/f%d.go"}}]}}`, 10+i, at.Format(time.RFC3339), i, i, i),
			fmt.Sprintf(`{"type":"user","uuid":"r%d","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c%d","content":"%s"}]}}`, 10+i, last.Format(time.RFC3339), i, strings.Repeat("x", 60<<10)))
	}
	check := func(name string, m QuickMeta, open bool) {
		t.Helper()
		if m.ClaudeTurn != open || m.TurnClosed == open {
			t.Errorf("%s: turn open %v, closed %v", name, m.ClaudeTurn, m.TurnClosed)
		}
		if !m.Activity.Equal(last) || !m.LastPromptAt.Equal(secondPrompt) || m.Mode != "acceptEdits" || !m.ModeAt.Equal(secondPrompt) {
			t.Errorf("%s: last exchange %v (want %v), last prompt %v, mode %q at %v", name, m.Activity, last, m.LastPromptAt, m.Mode, m.ModeAt)
		}
		if m.First != "first question" || m.Start != "/src/app" {
			t.Errorf("%s: first %q, started in %q", name, m.First, m.Start)
		}
	}
	m := ReadQuickMeta(path, writeTailLines(t, path, lines))
	for i := range 10 { // 600 KB of tool results, a read after each
		step(i)
		m = ReadQuickMetaSince(path, writeTailLines(t, path, lines), m, ReadHooks{})
	}
	st, _ := os.Stat(path)
	if st.Size() < Window+200<<10 {
		t.Fatalf("the prompt has to be out of the tail: %d bytes", st.Size())
	}
	check("read as it grew", m, true)
	check("first read", ReadQuickMeta(path, st), true)

	// The turn ends; hook receipts (no exchange, no turn) then fill the tail.
	lines = append(lines,
		fmt.Sprintf(`{"type":"assistant","uuid":"a9","timestamp":%q,"message":{"id":"m9","role":"assistant","content":[{"type":"text","text":"Read them all."}]}}`, last.Add(time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"type":"system","subtype":"turn_duration","uuid":"d9","parentUuid":"a9","timestamp":%q,"durationMs":600000}`, last.Add(2*time.Second).Format(time.RFC3339)))
	last = last.Add(time.Second)
	m = ReadQuickMetaSince(path, writeTailLines(t, path, lines), m, ReadHooks{})
	check("ended", m, false)
	for i := range 8 {
		lines = append(lines, fmt.Sprintf(`{"type":"system","subtype":"async_hook_response","uuid":"h%d","timestamp":%q,"content":"%s"}`, i,
			last.Add(time.Duration(i+1)*time.Hour).Format(time.RFC3339), strings.Repeat("y", 60<<10)))
		m = ReadQuickMetaSince(path, writeTailLines(t, path, lines), m, ReadHooks{})
	}
	check("its end out of the tail, read as it grew", m, false)
	st, _ = os.Stat(path)
	check("its end out of the tail, first read", ReadQuickMeta(path, st), false)
	if m.LastText != "Read them all." {
		t.Errorf("last text %q", m.LastText)
	}
}

// A session whose one prompt is its last exchange: the first prompt's time is the right one then, found before the
// tail like any other.
func TestQuickMetaFirstPromptIsTheLastExchangeWhenItIsTheOnlyOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	turns := twoTurnsFixture()
	firstPrompt := firstPromptTime()
	m := ReadQuickMeta(path, writeTailLines(t, path, []string{turns[0], requestBlob()}))
	if !m.Activity.Equal(firstPrompt) || !m.LastPromptAt.Equal(firstPrompt) || !m.ClaudeTurn || m.Mode != "plan" || m.First != "first question" {
		t.Fatalf("last exchange %v, last prompt %v, turn open %v, mode %q, first %q", m.Activity, m.LastPromptAt, m.ClaudeTurn, m.Mode, m.First)
	}
}

// A Codex rollout says its directory, version and client on its first line only: they stay when a turn has written
// more than the tail, and so does the turn (codex_more_test.go). Its last exchange is the turn's latest item, not the
// first prompt, when only tool output (no item) fills the tail.
func TestQuickMetaRolloutLongerThanTheTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout-2026-11-01T08-00-00-"+testCodexThread+".jsonl")
	lines := []string{
		`{"timestamp":"2026-11-01T08:00:00Z","type":"session_meta","payload":{"id":"` + testCodexThread + `","cwd":"/work","cli_version":"0.170.0","originator":"codex_cli_rs"}}`,
		`{"timestamp":"2026-11-01T08:00:00Z","type":"turn_context","payload":{"cwd":"/work","model":"gpt-5.5","approval_policy":"on-request","sandbox_policy":{"type":"workspace-write"}}}`,
		`{"timestamp":"2026-11-01T08:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-11-01T08:00:01Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"build it"}]}}}`,
		`{"timestamp":"2026-11-01T08:00:09Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
		`{"timestamp":"2026-11-04T01:00:00Z","type":"turn_context","payload":{"cwd":"/work","model":"gpt-5.5","approval_policy":"never","sandbox_policy":{"type":"danger-full-access"}}}`,
		`{"timestamp":"2026-11-04T01:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`,
		`{"timestamp":"2026-11-04T01:00:00Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u2","content":[{"type":"text","text":"now test it"}]}}}`,
		`{"timestamp":"2026-11-04T01:00:05Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"m2","content":[{"type":"Text","text":"Running the tests."}]}}}`,
	}
	for range 8 { // 512 KB of a command's output: no item
		lines = append(lines, `{"timestamp":"2026-11-04T01:00:06Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"`+strings.Repeat("x", 64<<10)+`"}}`)
	}
	before := ReadQuickMeta(path, writeTailLines(t, path, lines[:9]))
	st := writeTailLines(t, path, lines)
	secondPrompt, secondAnswer := secondPromptTime(), secondAnswerTime()
	for name, m := range map[string]QuickMeta{"first read": ReadQuickMeta(path, st), "read again": ReadQuickMetaSince(path, st, before, ReadHooks{})} {
		if !m.Codex || m.Cwd != "/work" || m.Version != "0.170.0" || m.Surface == "" || m.First != "build it" || m.Model != "gpt-5.5" {
			t.Errorf("%s: codex %v, cwd %q, version %q, surface %q, first %q, model %q", name, m.Codex, m.Cwd, m.Version, m.Surface, m.First, m.Model)
		}
		if !m.TurnOpen || m.TurnClosed {
			t.Errorf("%s: turn open %v, closed %v: the second turn runs", name, m.TurnOpen, m.TurnClosed)
		}
		if !m.Activity.Equal(secondAnswer) || !m.LastPromptAt.Equal(secondPrompt) || m.LastText != "Running the tests." {
			t.Errorf("%s: last exchange %v, last prompt %v, last text %q", name, m.Activity, m.LastPromptAt, m.LastText)
		}
		if m.Mode != "never" || m.Sandbox != "danger-full-access" {
			t.Errorf("%s: mode %q, sandbox %q, want the second turn's", name, m.Mode, m.Sandbox)
		}
	}
}

// placeBoundary writes lines, a pad and tail so that the first window read back from the tail's whole lines (lookBack's
// first, Window long) starts at at: what is read back is then cut there.
func placeBoundary(t *testing.T, path string, lines, tail []string, at int64) os.FileInfo {
	t.Helper()
	pad := func(n int64) string {
		return `{"type":"system","subtype":"async_hook_response","content":"` + strings.Repeat("p", int(n)) + `"}`
	}
	boundary := func(n int64) int64 {
		st := writeTailLines(t, path, append(append(lines[:len(lines):len(lines)], pad(n)), tail...))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		off := st.Size() - Window
		return off + int64(bytes.IndexByte(data[off:], '\n')) - Window
	}
	n := 2 * int64(Window)
	n += at - boundary(n)
	if n < 0 || boundary(n) != at {
		t.Fatalf("cannot place the boundary at %d", at)
	}
	st, _ := os.Stat(path)
	return st
}

// boundaries are the places lookBack's windows can cut lines: the start and the middle of each of lines from the
// first'th on.
func boundaries(lines []string, first int) []int64 {
	var at []int64
	pos := int64(0)
	for i, l := range lines {
		if i >= first {
			at = append(at, pos, pos+int64(len(l))/2)
		}
		pos += int64(len(l)) + 1
	}
	return at
}

// hookLines are lines that are no exchange, say nothing of a turn and fill a tail: the tail reads nothing of where the
// session stands, and lookBack reads all of it.
func hookLines(from time.Time) []string {
	var out []string
	for i := range 7 {
		out = append(out, fmt.Sprintf(`{"type":"system","subtype":"async_hook_response","uuid":"h%d","timestamp":%q,"content":"%s"}`, i,
			from.Add(time.Duration(i+1)*time.Minute).Format(time.RFC3339), strings.Repeat("y", 60<<10)))
	}
	return out
}

// lookBack reads where the session stood before the tail as one stretch of lines, whatever window cuts them: it does not
// take each "last X" from a window of its own. A long turn after one that ended on an API error has said nothing yet:
// it is open, in its own prompt's mode and time, and the error's words are the last ones. A local command after the
// error turn ends where it started: the turn stays ended, wherever a window parts the command from its output.
func TestQuickMetaLookBackKeepsTheNearestTurnWholeAcrossWindows(t *testing.T) {
	work := time.Date(2026, 11, 4, 1, 0, 0, 0, time.UTC)
	errTurn := errorTurnFixture()
	long := append(errTurn[:3:3],
		`{"type":"user","uuid":"u2","parentUuid":"d1","timestamp":"2026-11-04T01:00:00Z","permissionMode":"acceptEdits","message":{"role":"user","content":"read every file"}}`)
	last := work
	for i := range 6 {
		at := work.Add(time.Duration(i+1) * time.Minute)
		last = at.Add(time.Second)
		long = append(long,
			fmt.Sprintf(`{"type":"assistant","uuid":"a%d","timestamp":%q,"message":{"id":"t%d","role":"assistant","content":[{"type":"tool_use","id":"c%d","name":"Read","input":{"file_path":"/src/app/f%d.go"}}]}}`, 10+i, at.Format(time.RFC3339), i, i, i),
			fmt.Sprintf(`{"type":"user","uuid":"r%d","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c%d","content":"%s"}]}}`, 10+i, last.Format(time.RFC3339), i, strings.Repeat("x", 4<<10)))
	}
	command := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	local := append(errTurn[:3:3],
		`{"type":"user","uuid":"c1","parentUuid":"d1","timestamp":"2026-11-01T09:00:00Z","message":{"role":"user","content":"<command-name>/model</command-name>\n<command-message>model</command-message>\n<command-args>opus</command-args>"}}`,
		`{"type":"user","uuid":"c2","parentUuid":"c1","timestamp":"2026-11-01T09:00:01Z","message":{"role":"user","content":"<local-command-stdout>Set model to opus</local-command-stdout>"}}`)

	firstPrompt := firstPromptTime()
	for _, c := range []struct {
		name     string
		lines    []string
		open     bool
		activity time.Time
		prompt   time.Time
		mode     string
		tail     time.Time
	}{
		{"a long turn after an error turn", long, true, last, work, "acceptEdits", last},
		{"a local command after an error turn", local, false, command, firstPrompt, "plan", command},
	} {
		for _, at := range boundaries(c.lines, 1) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			m := ReadQuickMeta(path, placeBoundary(t, path, c.lines, hookLines(c.tail), at))
			if m.ClaudeTurn != c.open || m.TurnClosed == c.open {
				t.Errorf("%s, cut at %d: turn open %v, closed %v", c.name, at, m.ClaudeTurn, m.TurnClosed)
			}
			if m.LastText != "API Error: 500 Internal server error" || !m.LastTextAt.Equal(time.Date(2026, 11, 1, 8, 0, 5, 0, time.UTC)) {
				t.Errorf("%s, cut at %d: last text %q at %v, want the error turn's", c.name, at, m.LastText, m.LastTextAt)
			}
			if !m.Activity.Equal(c.activity) || !m.LastPromptAt.Equal(c.prompt) || m.Mode != c.mode {
				t.Errorf("%s, cut at %d: last exchange %v (want %v), last prompt %v (want %v), mode %q (want %q)", c.name, at,
					m.Activity, c.activity, m.LastPromptAt, c.prompt, m.Mode, c.mode)
			}
		}
	}
}

// A turn the user went back over while it was still in the tail (a rewind in the terminal, then a recap beside its
// prompt): what the last read knew came from that turn, and none of it stands. The session is as the turn before it
// left it, ended, with its words; not working, as the last read saw the rewound turn.
func TestQuickMetaRewoundTurnInTheTailThenARecap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	turns := twoTurnsFixture()
	lines := append(turns[:3:3], `{"type":"system","subtype":"async_hook_response","content":"`+strings.Repeat("p", Window)+`"}`,
		`{"type":"user","uuid":"u2","parentUuid":"d1","timestamp":"2026-11-04T01:00:00Z","permissionMode":"acceptEdits","message":{"role":"user","content":"rewrite everything"}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2026-11-04T01:00:05Z","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"Rewriting it all now."}]}}`)
	prev := ReadQuickMeta(path, writeTailLines(t, path, lines)) // the rewound turn, working
	if !prev.ClaudeTurn || prev.LastText != "Rewriting it all now." {
		t.Fatalf("the last read: turn open %v, last text %q", prev.ClaudeTurn, prev.LastText)
	}
	lines = append(lines,
		`{"type":"system","subtype":"turn_duration","uuid":"d2","parentUuid":"a2","timestamp":"2026-11-04T01:00:06Z","durationMs":6000}`,
		`{"type":"system","subtype":"away_summary","uuid":"s1","parentUuid":"d1","timestamp":"2026-11-04T03:00:00Z","content":"You went back to before the rewrite."}`)
	st := writeTailLines(t, path, lines)
	for name, m := range map[string]QuickMeta{"read again": ReadQuickMetaSince(path, st, prev, ReadHooks{}), "first read": ReadQuickMeta(path, st)} {
		if m.ClaudeTurn || !m.TurnClosed {
			t.Errorf("%s: turn open %v, closed %v: the turn gone back over is not the session's", name, m.ClaudeTurn, m.TurnClosed)
		}
		if m.LastText != "first answer" || !m.LastTextAt.Equal(time.Date(2026, 11, 1, 8, 0, 5, 0, time.UTC)) {
			t.Errorf("%s: last text %q at %v, want the first answer", name, m.LastText, m.LastTextAt)
		}
	}
}

func TestQuickMetaLateCodexCommandDoesNotMoveTurnActivity(t *testing.T) {
	secondAnswer := secondAnswerTime()
	for _, gap := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed turn outside tail=%t", gap), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			lines := []string{
				`{"timestamp":"2026-11-04T01:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
				`{"timestamp":"2026-11-04T01:00:01Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Check the file"}]}}}`,
				`{"timestamp":"2026-11-04T01:00:05Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"AgentMessage","id":"m1","content":[{"type":"Text","text":"The file is ready."}]}}}`,
				`{"timestamp":"2026-11-04T01:00:06Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
			}
			before := ReadQuickMeta(path, writeTailLines(t, path, lines))
			if gap {
				lines = append(lines, `{"timestamp":"2026-11-04T01:02:00Z","type":"response_item","payload":{"type":"function_call_output","output":"`+strings.Repeat("x", Window)+`"}}`)
			}
			lines = append(lines, `{"timestamp":"2026-11-04T01:04:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t1","item":{"type":"CommandExecution","id":"c1","status":"completed","aggregated_output":"ok"}}}`)
			st := writeTailLines(t, path, lines)
			for name, m := range map[string]QuickMeta{"cold": ReadQuickMeta(path, st), "warm": ReadQuickMetaSince(path, st, before, ReadHooks{})} {
				if at := LastUsed(m.Activity, st); !at.Equal(secondAnswer) || !m.TurnClosed || m.TurnOpen {
					t.Errorf("%s: updated at %v, open %v, closed %v; want the same closed turn at %v", name, at, m.TurnOpen, m.TurnClosed, secondAnswer)
				}
			}
			lines = append(lines,
				`{"timestamp":"2026-11-04T01:05:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t2"}}`,
				`{"timestamp":"2026-11-04T01:05:05Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"t2","item":{"type":"CommandExecution","id":"c2","status":"completed","aggregated_output":"new output"}}}`,
				`{"timestamp":"2026-11-04T01:05:06Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2"}}`,
			)
			st = writeTailLines(t, path, lines)
			want := time.Date(2026, 11, 4, 1, 5, 5, 0, time.UTC)
			if got := LastUsed(ReadQuickMeta(path, st).Activity, st); !got.Equal(want) {
				t.Fatalf("updated at %v after the new turn, want %v", got, want)
			}
		})
	}
}

func TestQuickMetaDoesNotCarryPreCompactionTokensAcrossLargeGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude-compact-gap.jsonl")
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	lines := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-28T09:50:00Z","message":{"role":"user","content":"start"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-12-28T09:51:00Z","message":{"id":"m1","role":"assistant","usage":{"input_tokens":190000},"content":[{"type":"text","text":"working"}]}}`,
		`{"type":"system","subtype":"turn_duration","uuid":"d1","parentUuid":"a1","timestamp":"2026-12-28T09:51:05Z","durationMs":5000}`,
	}
	prev := ReadQuickMeta(path, writeTailLines(t, path, lines))
	if prev.ContextTokens != 190000 || prev.ContextCompacted {
		t.Fatalf("initial quickMeta = tokens=%d compacted=%v, want 190000/false", prev.ContextTokens, prev.ContextCompacted)
	}
	summary := strings.Repeat("summary ", (Window/8)+1024)
	lines = append(lines,
		`{"type":"system","subtype":"compact_boundary","uuid":"cb1","timestamp":"`+now.Format(time.RFC3339)+`","compactMetadata":{"trigger":"auto","preTokens":190000}}`,
		`{"type":"user","uuid":"s1","parentUuid":"cb1","isCompactSummary":true,"timestamp":"`+now.Add(time.Second).Format(time.RFC3339)+`","message":{"role":"user","content":"`+summary+`"}}`,
	)
	st := writeTailLines(t, path, lines)
	got := ReadQuickMetaSince(path, st, prev, ReadHooks{})
	if got.ContextTokens != 0 || !got.ContextCompacted {
		t.Fatalf("after out-of-tail compact_boundary: tokens=%d compacted=%v, want 0/true", got.ContextTokens, got.ContextCompacted)
	}
}
