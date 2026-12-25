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

func TestCheckExternalWatchWithReceipt(t *testing.T) {
	watchWithGate := w.ExternalWatch{
		ID: "watch_receipt_1",
		ExternalWatchInput: w.ExternalWatchInput{
			MachineID: "srv",
			RunIf:     &w.ExternalWatchRunIf{Command: "test -e /tmp/gate", Timeout: 10, OnError: w.ExternalWatchRunIfErrorSkip},
		},
	}

	t.Run("skips hasHit and RPC when watch has no run_if", func(t *testing.T) {
		h := &watchCheckHost{defaultMachine: "srv"}
		c := &Component{host: h}
		hasHitCalls := 0
		ok, err := c.CheckExternalWatchWithReceipt(t.Context(), w.ExternalWatch{ID: "w_plain"}, "ev-1", func(context.Context, w.ExternalWatchID, string) (bool, error) {
			hasHitCalls++
			return true, nil
		})
		if err != nil || !ok || hasHitCalls != 0 || h.calls != 0 {
			t.Fatalf("got ok=%v err=%v hasHitCalls=%d rpcCalls=%d, want true nil 0 0", ok, err, hasHitCalls, h.calls)
		}
	})

	t.Run("existing hit receipt skips run_if RPC", func(t *testing.T) {
		h := &watchCheckHost{defaultMachine: "srv", result: proto.RoutineCheckResult{ExitCode: 0}}
		c := &Component{host: h}
		ok, err := c.CheckExternalWatchWithReceipt(t.Context(), watchWithGate, "ev-claimed", func(context.Context, w.ExternalWatchID, string) (bool, error) {
			return true, nil
		})
		if err != nil || ok || h.calls != 0 {
			t.Fatalf("existing receipt ran run_if: ok=%v err=%v rpcCalls=%d, want false nil 0", ok, err, h.calls)
		}
	})

	t.Run("hasHit store error fails safe without running run_if", func(t *testing.T) {
		h := &watchCheckHost{defaultMachine: "srv", result: proto.RoutineCheckResult{ExitCode: 0}}
		c := &Component{host: h}
		wantErr := errors.New("db offline")
		ok, err := c.CheckExternalWatchWithReceipt(t.Context(), watchWithGate, "ev-err", func(context.Context, w.ExternalWatchID, string) (bool, error) {
			return false, wantErr
		})
		if !errors.Is(err, wantErr) || ok || h.calls != 0 {
			t.Fatalf("store error ran run_if: ok=%v err=%v rpcCalls=%d", ok, err, h.calls)
		}
	})

	t.Run("unclaimed event evaluates run_if normally", func(t *testing.T) {
		h := &watchCheckHost{defaultMachine: "srv", result: proto.RoutineCheckResult{ExitCode: 1}}
		c := &Component{host: h}
		ok, err := c.CheckExternalWatchWithReceipt(t.Context(), watchWithGate, "ev-skip", func(context.Context, w.ExternalWatchID, string) (bool, error) {
			return false, nil
		})
		if err != nil || ok || h.calls != 1 {
			t.Fatalf("skip result: ok=%v err=%v rpcCalls=%d, want false nil 1", ok, err, h.calls)
		}

		h.result = proto.RoutineCheckResult{ExitCode: 0}
		ok, err = c.CheckExternalWatchWithReceipt(t.Context(), watchWithGate, "ev-pass", func(context.Context, w.ExternalWatchID, string) (bool, error) {
			return false, nil
		})
		if err != nil || !ok || h.calls != 2 {
			t.Fatalf("pass result: ok=%v err=%v rpcCalls=%d, want true nil 2", ok, err, h.calls)
		}
	})
}

func TestExternalWatchApprovalSummaryIncludesTriggerGateFields(t *testing.T) {
	baseSpec := func(onError w.ExternalWatchRunIfErrorPolicy) w.ExternalWatchInput {
		return w.ExternalWatchInput{
			Title: "Oncall watch",
			PreFilter: w.ExternalPreFilter{
				ExcludeBots:   true,
				MatchBodyOnly: true,
			},
			DelaySeconds: 45,
			RunIf:        &w.ExternalWatchRunIf{Command: "test -e /tmp/oncall", OnError: onError},
			OnMatch:      w.ExternalWatchActionWake,
		}
	}

	for _, onError := range []w.ExternalWatchRunIfErrorPolicy{"", w.ExternalWatchRunIfErrorSkip} {
		label := string(onError)
		if label == "" {
			label = "default"
		}
		t.Run("fail_closed_"+label, func(t *testing.T) {
			spec := baseSpec(onError)
			for _, tc := range []struct {
				lang   i18n.Lang
				want   []string
				forbid []string
			}{
				{
					lang:   i18n.En,
					want:   []string{"Exclude bot/app senders.", "message body only", "45s", "test -e /tmp/oncall", "on_error=skip", "fail-closed", "timeout"},
					forbid: []string{"fail-open", "on_error=run"},
				},
				{
					lang:   i18n.ZhHans,
					want:   []string{"排除机器人", "消息正文", "45 秒", "test -e /tmp/oncall", "on_error=skip", "fail-closed", "超时"},
					forbid: []string{"fail-open", "on_error=run"},
				},
				{
					lang:   i18n.Ja,
					want:   []string{"ボット", "本文のみ", "45 秒", "test -e /tmp/oncall", "on_error=skip", "fail-closed", "タイムアウト"},
					forbid: []string{"fail-open", "on_error=run"},
				},
			} {
				summary := ExternalWatchApprovalSummary(tc.lang, false, "Lark", spec)
				for _, sub := range tc.want {
					if !strings.Contains(summary, sub) {
						t.Errorf("%s summary missing %q:\n%s", tc.lang, sub, summary)
					}
				}
				for _, sub := range tc.forbid {
					if strings.Contains(summary, sub) {
						t.Errorf("%s fail-closed summary must not contain %q:\n%s", tc.lang, sub, summary)
					}
				}
			}
		})
	}

	t.Run("fail_open_run", func(t *testing.T) {
		spec := baseSpec(w.ExternalWatchRunIfErrorRun)
		for _, tc := range []struct {
			lang   i18n.Lang
			want   []string
			forbid []string
		}{
			{
				lang:   i18n.En,
				want:   []string{"test -e /tmp/oncall", "on_error=run", "fail-open", "only exit 1 skips silently", "exit >1", "timeout", "node/RPC"},
				forbid: []string{"on_error=skip", "fail-closed"},
			},
			{
				lang:   i18n.ZhHans,
				want:   []string{"test -e /tmp/oncall", "on_error=run", "fail-open", "仅退出码 1 静默跳过", "退出码 >1", "超时", "节点/RPC"},
				forbid: []string{"on_error=skip", "fail-closed"},
			},
			{
				lang:   i18n.Ja,
				want:   []string{"test -e /tmp/oncall", "on_error=run", "fail-open", "終了コード 1 のみ静かにスキップ", "終了コード 2 以上", "タイムアウト", "ノード/RPC"},
				forbid: []string{"on_error=skip", "fail-closed"},
			},
		} {
			summary := ExternalWatchApprovalSummary(tc.lang, false, "Lark", spec)
			for _, sub := range tc.want {
				if !strings.Contains(summary, sub) {
					t.Errorf("%s fail-open summary missing %q:\n%s", tc.lang, sub, summary)
				}
			}
			for _, sub := range tc.forbid {
				if strings.Contains(summary, sub) {
					t.Errorf("%s fail-open summary must not contain %q:\n%s", tc.lang, sub, summary)
				}
			}
		}
	})
}
