package schedule

import (
	"context"
	"errors"
	"strings"
	"testing"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

type watchCheckHost struct {
	Host
	defaultMachine string
	nodeLayer      bool
	calls          int
	lastMachine    string
	lastMethod     string
	lastParams     proto.RoutineCheckParams
	result         proto.RoutineCheckResult
	err            error
	logs           []string
}

func (h *watchCheckHost) SettingsMachineID(context.Context) string { return h.defaultMachine }
func (h *watchCheckHost) NodeLayer() bool                          { return h.nodeLayer }
func (h *watchCheckHost) Logf(format string, args ...any) {
	h.logs = append(h.logs, format)
}
func (h *watchCheckHost) invoke(_ context.Context, machine, method string, params, out any) error {
	h.calls++
	h.lastMachine = machine
	h.lastMethod = method
	if p, ok := params.(proto.RoutineCheckParams); ok {
		h.lastParams = p
	}
	if h.err != nil {
		return h.err
	}
	if res, ok := out.(*proto.RoutineCheckResult); ok {
		*res = h.result
	}
	return nil
}
func (h *watchCheckHost) Call(ctx context.Context, machine, method string, params, out any) error {
	return h.invoke(ctx, machine, method, params, out)
}
func (h *watchCheckHost) NodeCall(ctx context.Context, machine, method string, params, out any) error {
	return h.invoke(ctx, machine, method, params, out)
}

func TestCheckExternalWatch(t *testing.T) {
	t.Run("no run_if proceeds with zero RPC calls", func(t *testing.T) {
		h := &watchCheckHost{defaultMachine: "srv"}
		c := &Component{host: h}
		if !c.CheckExternalWatch(t.Context(), w.ExternalWatch{ID: "w_plain"}) {
			t.Fatal("watch without run_if should proceed")
		}
		if h.calls != 0 {
			t.Fatalf("calls = %d, want 0", h.calls)
		}
	})

	for _, tc := range []struct {
		name      string
		machine   w.ExternalWatchMachineID
		nodeLayer bool
		onError   w.ExternalWatchRunIfErrorPolicy
		result    proto.RoutineCheckResult
		err       error
		want      bool
		wantMach  string
	}{
		{
			name:     "exit 0 proceeds on watch machine",
			machine:  "mac-1",
			result:   proto.RoutineCheckResult{ExitCode: 0},
			want:     true,
			wantMach: "mac-1",
		},
		{
			name:      "exit 0 uses settings default machine over node layer",
			nodeLayer: true,
			result:    proto.RoutineCheckResult{ExitCode: 0},
			want:      true,
			wantMach:  "srv",
		},
		{
			name:     "exit 1 skips silently even when on_error=run",
			machine:  "srv",
			onError:  w.ExternalWatchRunIfErrorRun,
			result:   proto.RoutineCheckResult{ExitCode: 1, Reason: "already handled"},
			want:     false,
			wantMach: "srv",
		},
		{
			name:     "exit 2 skips silently by default",
			machine:  "srv",
			result:   proto.RoutineCheckResult{ExitCode: 2, Reason: "script failure"},
			want:     false,
			wantMach: "srv",
		},
		{
			name:     "exit 2 proceeds when on_error=run",
			machine:  "srv",
			onError:  w.ExternalWatchRunIfErrorRun,
			result:   proto.RoutineCheckResult{ExitCode: 2, Reason: "script failure"},
			want:     true,
			wantMach: "srv",
		},
		{
			name:     "rpc error skips silently when on_error=skip",
			machine:  "srv",
			onError:  w.ExternalWatchRunIfErrorSkip,
			err:      errors.New("node offline"),
			want:     false,
			wantMach: "srv",
		},
		{
			name:     "rpc error proceeds when on_error=run",
			machine:  "srv",
			onError:  w.ExternalWatchRunIfErrorRun,
			err:      errors.New("node offline"),
			want:     true,
			wantMach: "srv",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &watchCheckHost{
				defaultMachine: "srv",
				nodeLayer:      tc.nodeLayer,
				result:         tc.result,
				err:            tc.err,
			}
			c := &Component{host: h}
			watch := w.ExternalWatch{
				ID: "watch_check_1",
				ExternalWatchInput: w.ExternalWatchInput{
					MachineID: tc.machine,
					RunIf: &w.ExternalWatchRunIf{
						Command: "test -e /tmp/gate",
						Timeout: 12,
						OnError: tc.onError,
					},
				},
			}
			got := c.CheckExternalWatch(t.Context(), watch)
			if got != tc.want {
				t.Fatalf("CheckExternalWatch = %v, want %v", got, tc.want)
			}
			if h.calls != 1 || h.lastMethod != proto.MethodRoutineCheck || h.lastMachine != tc.wantMach ||
				h.lastParams.Command != "test -e /tmp/gate" || h.lastParams.Timeout != 12 {
				t.Fatalf("unexpected RPC call: calls=%d method=%q machine=%q params=%+v", h.calls, h.lastMethod, h.lastMachine, h.lastParams)
			}
		})
	}
}

func TestExternalWatchApprovalSummaryIncludesTriggerGateFields(t *testing.T) {
	spec := w.ExternalWatchInput{
		Title: "Oncall watch",
		PreFilter: w.ExternalPreFilter{
			ExcludeBots:   true,
			MatchBodyOnly: true,
		},
		DelaySeconds: 45,
		RunIf:        &w.ExternalWatchRunIf{Command: "test -e /tmp/oncall"},
		OnMatch:      w.ExternalWatchActionWake,
	}
	for _, tc := range []struct {
		lang i18n.Lang
		want []string
	}{
		{i18n.En, []string{"Exclude bot/app senders.", "message body only", "45s", "test -e /tmp/oncall"}},
		{i18n.ZhHans, []string{"排除机器人", "消息正文", "45 秒", "test -e /tmp/oncall"}},
		{i18n.Ja, []string{"ボット", "本文のみ", "45 秒", "test -e /tmp/oncall"}},
	} {
		summary := ExternalWatchApprovalSummary(tc.lang, false, "Lark", spec)
		for _, sub := range tc.want {
			if !strings.Contains(summary, sub) {
				t.Errorf("%s summary missing %q:\n%s", tc.lang, sub, summary)
			}
		}
	}
}
