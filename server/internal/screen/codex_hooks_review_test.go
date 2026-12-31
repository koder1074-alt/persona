package screen

import (
	"strings"
	"testing"
)

func TestCodexHooksReviewVisibleDetail(t *testing.T) {
	// The native 40-column picker wraps both the warning and the last option.
	// Only the count and warning belong to its body, even after tool output.
	const picker = "  Hooks need review\n  COUNT\n  Hooks can run outside the sandbox\n  after you trust them.\n\n" +
		"› 1. Review hooks\n  2. Trust all and continue\n  3. Continue without trusting (hooks\n     won't run)\n\n  enter confirm · esc skip\n"
	for _, count := range []string{"1 hook is new or changed.", "2 hooks are new or changed."} {
		text := strings.Replace(picker, "COUNT", count, 1)
		history := "• Ran PreToolUse (Bash)\n  " + strings.Repeat("x", 4096) + "\n\n"
		for _, visible := range []string{text, history + text} {
			if !CodexHooksReview(visible) {
				t.Fatalf("missed review for %q", count)
			}
			d := ParseDialog(visible)
			if got := strings.Join(strings.Fields(d.Detail), " "); got != count+" Hooks can run outside the sandbox after you trust them." {
				t.Fatalf("unexpected review detail %q", got)
			}
		}
		if CodexHooksReview(text + "\n› Ask Codex to do anything\n\n  ? for shortcuts\n") {
			t.Fatal("accepted a historical picker")
		}
	}
}
