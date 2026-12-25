package externalbindingadapt_test

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestWatchTriggerGateValidationAndNormalization(t *testing.T) {
	lark := assistantwire.ExternalRef{Provider: "lark", Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "oc_group"}}

	got, err := externalbindingadapt.WatchInput(assistantwire.ExternalWatchInput{
		Title:       "Alert gate",
		ExternalRef: lark,
		PreFilter: assistantwire.ExternalPreFilter{
			Keywords:      []string{"Urgent"},
			ExcludeBots:   true,
			MatchBodyOnly: true,
		},
		OnMatch:      assistantwire.ExternalWatchActionWake,
		RunIf:        &assistantwire.ExternalWatchRunIf{Command: "test -e /tmp/oncall"},
		DelaySeconds: 45,
	})
	if err != nil {
		t.Fatalf("valid trigger gate input: %v", err)
	}
	if !got.PreFilter.ExcludeBots || !got.PreFilter.MatchBodyOnly {
		t.Fatalf("pre_filter flags lost: %+v", got.PreFilter)
	}
	if got.DelaySeconds != 45 {
		t.Fatalf("delay_seconds = %d, want 45", got.DelaySeconds)
	}
	if got.RunIf == nil || got.RunIf.Command != "test -e /tmp/oncall" || got.RunIf.Timeout != 30 || got.RunIf.OnError != assistantwire.ExternalWatchRunIfErrorSkip {
		t.Fatalf("normalized run_if = %+v", got.RunIf)
	}

	// Explicit timeout and on_error=run preserve values cleanly.
	explicit, err := externalbindingadapt.WatchInput(assistantwire.ExternalWatchInput{
		ExternalRef:  lark,
		OnMatch:      assistantwire.ExternalWatchActionNotify,
		RunIf:        &assistantwire.ExternalWatchRunIf{Command: "echo ok", Timeout: 15, OnError: " RUN "},
		DelaySeconds: 3600,
	})
	if err != nil {
		t.Fatalf("explicit run_if: %v", err)
	}
	if explicit.RunIf == nil || explicit.RunIf.Timeout != 15 || explicit.RunIf.OnError != assistantwire.ExternalWatchRunIfErrorRun || explicit.DelaySeconds != 3600 {
		t.Fatalf("explicit normalized watch = %+v", explicit)
	}

	// Invalid run_if inputs are rejected.
	for _, tc := range []struct {
		name  string
		runIf *assistantwire.ExternalWatchRunIf
		delay int
		want  string
	}{
		{"empty command", &assistantwire.ExternalWatchRunIf{Command: "   "}, 0, "run_if.command"},
		{"oversized command", &assistantwire.ExternalWatchRunIf{Command: strings.Repeat("a", 4097)}, 0, "run_if.command"},
		{"nul byte command", &assistantwire.ExternalWatchRunIf{Command: "echo \x00hi"}, 0, "run_if.command"},
		{"invalid utf8 command", &assistantwire.ExternalWatchRunIf{Command: "echo \xff"}, 0, "run_if.command"},
		{"negative timeout", &assistantwire.ExternalWatchRunIf{Command: "true", Timeout: -1}, 0, "run_if.timeout_s"},
		{"timeout above max", &assistantwire.ExternalWatchRunIf{Command: "true", Timeout: 61}, 0, "run_if.timeout_s"},
		{"invalid on_error", &assistantwire.ExternalWatchRunIf{Command: "true", OnError: "retry"}, 0, "run_if.on_error"},
		{"negative delay", nil, -1, "delay_seconds"},
		{"delay above max", nil, 3601, "delay_seconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := externalbindingadapt.WatchInput(assistantwire.ExternalWatchInput{
				ExternalRef:  lark,
				OnMatch:      assistantwire.ExternalWatchActionWake,
				RunIf:        tc.runIf,
				DelaySeconds: tc.delay,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
