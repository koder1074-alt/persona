package models

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/startfailure"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func terminalReviewStartError() error {
	return &rpc.Error{Code: proto.CodeAgentStartStalled, Message: "Hooks need review", Data: json.RawMessage(`{"delivered":"none","reason":"hooks_review"}`)}
}

func recordHooksReviewStart(c *Component, ctx context.Context, machine, launcher string) {
	c.recordStartFailure(ctx, machine, launcher, "Hooks need review", startfailure.Observe(terminalReviewStartError(), nil, ""))
}

func TestHooksReviewBlocksOnlyThatCodexAndDedupesOwnerNotice(t *testing.T) {
	h := newHealthCleanupHost(t)
	h.standalone = true
	h.SetDevices(assistantwire.Device{ID: "box-a", Name: "Desk A"}, assistantwire.Device{ID: "box-b", Name: "Desk B"})
	c := New(h)
	ctx := t.Context()

	recordHooksReviewStart(c, ctx, "box-a", "codex")
	got := healthState(c, "box-a", "codex")
	if got.Kind != ErrKindTerminalReview || got.State != HealthBlocked || !got.Unusable() || got.RepairNow() {
		t.Fatalf("hooks review health = %+v, want blocked, unusable and never repaired", got)
	}
	if got.BlockedReason == "" || got.TerminalReviewNotifiedAt.IsZero() || !got.TerminalReviewNoticeActive {
		t.Fatalf("missing actionable block or notice receipt: %+v", got)
	}
	if r := healthState(c, "box-a", "claude"); r.State != "" {
		t.Fatalf("same computer's other launcher changed: %+v", r)
	}
	if r := healthState(c, "box-b", "codex"); r.State != "" {
		t.Fatalf("another computer's Codex changed: %+v", r)
	}
	if pushes := h.Pushes(); len(pushes) != 1 {
		t.Fatalf("pushes = %d, want 1", len(pushes))
	} else {
		n := pushes[0]
		if n.DeviceID != "box-a" || n.Subtitle != "Desk A" || n.Level != assistantwire.LevelP1 || n.GateClass != assistantwire.PushGateSubscribed || n.ID == "" || n.RelatedKey == "" {
			t.Fatalf("notice = %+v", n)
		}
	}

	for range 4 {
		recordHooksReviewStart(c, ctx, "box-a", "codex")
	}
	if pushes := h.Pushes(); len(pushes) != 1 {
		t.Fatalf("repeated unresolved failures pushed %d times, want 1", len(pushes))
	}
	recordHooksReviewStart(c, ctx, "box-b", "codex")
	if pushes := h.Pushes(); len(pushes) != 2 {
		t.Fatalf("another machine did not get its own reminder: %d", len(pushes))
	}
}

func TestHooksReviewConcurrentFailuresNotifyOnce(t *testing.T) {
	h := newHealthCleanupHost(t)
	h.standalone = true
	c := New(h)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recordHooksReviewStart(c, t.Context(), "box", "codex")
		}()
	}
	wg.Wait()
	if pushes := h.Pushes(); len(pushes) != 1 {
		t.Fatalf("concurrent failures pushed %d times, want 1", len(pushes))
	}
}

func TestHooksReviewRecoveryAndDurableCooldown(t *testing.T) {
	h := newHealthCleanupHost(t)
	h.standalone = true
	c := New(h)
	ctx := t.Context()
	recordHooksReviewStart(c, ctx, "box", "codex")
	first := healthState(c, "box", "codex")

	reloaded := New(h)
	if r := healthState(reloaded, "box", "codex"); !r.TerminalReviewNoticeActive || !r.TerminalReviewNotifiedAt.Equal(first.TerminalReviewNotifiedAt) {
		t.Fatalf("durable notice receipt did not reload: %+v", r)
	}
	recordHooksReviewStart(reloaded, ctx, "box", "codex")
	if pushes := h.Pushes(); len(pushes) != 1 {
		t.Fatalf("restart repeated the unresolved notice: %d", len(pushes))
	}

	reloaded.RecordStartSuccess(ctx, "box", "codex")
	if r := healthState(reloaded, "box", "codex"); r.State != HealthOK || r.Kind != "" || r.Unusable() || r.TerminalReviewNoticeActive {
		t.Fatalf("successful start did not recover Codex: %+v", r)
	}
	recordHooksReviewStart(reloaded, ctx, "box", "codex")
	if pushes := h.Pushes(); len(pushes) != 1 {
		t.Fatalf("failure immediately after recovery bypassed cooldown: %d", len(pushes))
	}

	expired := time.Now().Add(-terminalReviewNoticeCooldown - time.Minute)
	reloaded.health.Mu.Lock()
	reloaded.HealthLoadLocked(ctx)
	reloaded.health.Recs[ChannelHealthKey("box", "native:codex")].TerminalReviewNotifiedAt = expired
	reloaded.health.Mu.Unlock()
	reloaded.RecordStartSuccess(ctx, "box", "codex")
	recordHooksReviewStart(reloaded, ctx, "box", "codex")
	if pushes := h.Pushes(); len(pushes) != 2 {
		t.Fatalf("expired cooldown did not allow one new notice: %d", len(pushes))
	}
}

func TestHooksReviewSkipsAutomaticProbeButAllowsExplicitRecovery(t *testing.T) {
	h := newHealthCleanupHost(t)
	h.standalone = true
	c := New(h)
	ctx := t.Context()
	recordHooksReviewStart(c, ctx, "box", "codex")
	if rc, retry := c.claimRefusedStart(ctx, "box", "codex"); rc != nil || retry {
		t.Fatalf("claimed automatic hooks-review probe: rc=%v retry=%v", rc, retry)
	}
	if r, bad := c.LauncherUnusableNow(ctx, "box", "codex"); !bad || r.Kind != ErrKindTerminalReview {
		t.Fatalf("unusable now = %+v, %v", r, bad)
	}
	c.RecordHealth(ctx, "box", "codex", HealthResult{Ok: true, Agent: "codex", Source: HealthSourceCheck})
	if r := healthState(c, "box", "codex"); r.State != HealthOK || r.Unusable() {
		t.Fatalf("explicit successful check did not recover: %+v", r)
	}
}

func TestHooksReviewHealthyMachineDetourAndSummary(t *testing.T) {
	h := newHealthCleanupHost(t)
	h.standalone = true
	h.healthCleanupHostStub.Host = terminalReviewPlacementHost{}
	h.SetDevices(
		assistantwire.Device{ID: "blocked", Name: "Desk A", Reachable: true},
		assistantwire.Device{ID: "healthy", Name: "Desk B", Reachable: true},
	)
	h.HandleCalls(func(_ context.Context, _, method string, _ any) (any, error) {
		if method == assistantwire.DeviceLaunchersList {
			return map[string]any{"launchers": []proto.Launcher{{Name: "codex", Agent: "codex", Source: "path"}}}, nil
		}
		return nil, assistantwire.ErrNoDevice
	})
	c := New(h)
	ctx := t.Context()
	recordHooksReviewStart(c, ctx, "blocked", "codex")

	if _, bad := c.LauncherUnusableNow(ctx, "blocked", "codex"); !bad {
		t.Fatal("automatic placement did not keep the review-blocked launcher out")
	}
	alt, moved := c.HealthyMachine(ctx, "codex", "blocked")
	if !moved || alt.ID != "healthy" {
		t.Fatalf("healthy alternative = %+v, moved=%v", alt, moved)
	}
	failed, names, _, loaded := c.MachineHealthSummary(ctx, "blocked")
	if !loaded || !slices.Contains(names, "codex") || len(failed) != 1 || failed[0].Kind != ErrKindTerminalReview {
		t.Fatalf("machine health summary = failed=%+v names=%v loaded=%v", failed, names, loaded)
	}
	if names := c.HealthLines(ctx, "blocked"); !strings.Contains(names, "launcher=codex · blocked · terminal_review") {
		t.Fatalf("agents health lines lack the actionable kind: %s", names)
	}
}

type terminalReviewPlacementHost struct{ Host }

func (terminalReviewPlacementHost) PlacementCandidate(context.Context, string, *int) {}
func (terminalReviewPlacementHost) PlacementHit(context.Context, string, string, i18n.Args) {
}

func TestTerminalReviewNoticeTrilingual(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		t.Run(string(lang), func(t *testing.T) {
			h := newHealthCleanupHost(t)
			h.standalone = true
			h.SetHello(assistantwire.Hello{Locale: string(lang)})
			c := New(h)
			recordHooksReviewStart(c, t.Context(), "box", "codex")
			pushes := h.Pushes()
			if len(pushes) != 1 {
				t.Fatalf("pushes = %d, want 1", len(pushes))
			}
			for _, text := range []string{pushes[0].Title, pushes[0].Body} {
				if text == "" || strings.Contains(text, "{launcher}") || !strings.Contains(text, "codex") {
					t.Errorf("%s localized notice %q lacks the launcher or kept its placeholder", lang, text)
				}
			}
			if !strings.Contains(pushes[0].Body, "Persona") {
				t.Errorf("%s notice body %q does not preserve the manual-review boundary", lang, pushes[0].Body)
			}
		})
	}
}

func TestTerminalReviewManualRetryPassesTaskPlacementOnly(t *testing.T) {
	newRequest := func() LaunchResolveReq {
		return LaunchResolveReq{
			EntryPoint:   "task_plan",
			TaskDispatch: true,
			Draft:        assistantwire.LaunchDraftInput{Machine: "box", Workdir: "/code/app", Launcher: "codex"},
			Caller:       assistantwire.LaunchCallerInput{Ceiling: "full", Outbound: "allowed"},
		}
	}

	for _, tc := range []struct {
		name string
		ctx  func(context.Context) context.Context
		want bool
	}{
		{name: "ordinary dispatch stays blocked", ctx: func(ctx context.Context) context.Context { return ctx }, want: false},
		{name: "automatic retry stays blocked", ctx: func(ctx context.Context) context.Context {
			return WithRetryDeferUnhealthy(ctx, false, true)
		}, want: false},
		{name: "manual retry may reach the start guard", ctx: func(ctx context.Context) context.Context {
			return WithRetryDeferUnhealthy(ctx, true, false)
		}, want: true},
		{name: "automatic recovery after a manual retry stays blocked", ctx: func(ctx context.Context) context.Context {
			return WithRetryDeferUnhealthy(ctx, true, true)
		}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newRoleLaunchComponent(t)
			ctx := tc.ctx(t.Context())
			recordHooksReviewStart(c, t.Context(), "box", "codex")
			wire, _, err := c.ResolveTaskPlacement(ctx, newRequest())
			if tc.want {
				if err != nil || wire.LegacyLauncher != "codex" {
					t.Fatalf("manual retry resolution = %+v, err=%v; want codex", wire, err)
				}
				return
			}
			if err == nil || HealthBlockedLauncher(err) != "codex" {
				t.Fatalf("automatic resolution = %+v, err=%v; want codex health refusal", wire, err)
			}
		})
	}
}

func TestTerminalReviewExplicitAgentLaunchIsDeferredToRealStart(t *testing.T) {
	c, _ := newRoleLaunchComponent(t)
	ctx := t.Context()
	recordHooksReviewStart(c, ctx, "box", "codex")
	req := LaunchResolveReq{
		EntryPoint: "agent_start",
		Draft:      assistantwire.LaunchDraftInput{Machine: "box", Workdir: "/code/app", Launcher: "codex"},
		Caller:     assistantwire.LaunchCallerInput{Ceiling: "full", Outbound: "allowed"},
	}
	wire, err := c.ResolveAgentLaunch(ctx, req, StartPick{Launcher: "codex"})
	if err != nil || wire.LegacyLauncher != "codex" {
		t.Fatalf("explicit agent launch = %+v, err=%v; want codex Try anyway", wire, err)
	}
}

func TestTerminalReviewPeriodicCheckSkipsUntilExplicitCheckOrStart(t *testing.T) {
	h := newHealthCleanupHost(t)
	h.standalone = true
	dev := assistantwire.Device{ID: "box", Name: "box", Online: true, Reachable: true}
	h.SetDevices(dev)
	checks := 0
	h.HandleCalls(func(_ context.Context, target, method string, _ any) (any, error) {
		if target != dev.ID {
			return nil, assistantwire.ErrNoDevice
		}
		switch method {
		case assistantwire.DeviceLaunchersList:
			return map[string]any{"launchers": []proto.Launcher{{Name: "codex", Agent: "codex", Source: "zshrc"}}}, nil
		case assistantwire.DeviceLaunchersCheck:
			checks++
			return proto.LauncherCheck{OK: true, Agent: "codex"}, nil
		default:
			return nil, assistantwire.ErrNoDevice
		}
	})
	c := New(h)
	c.discoveredAllowAll = true
	ctx := t.Context()
	recordHooksReviewStart(c, ctx, dev.ID, "codex")
	editHealth(c, dev.ID, "codex", func(r *LauncherHealth) {
		r.CheckedAt = time.Now().Add(-2 * time.Hour)
	})

	c.CheckMachine(ctx, dev, HealthConfig{on: true, Interval: time.Hour}, false, "")
	if checks != 0 {
		t.Fatalf("periodic probe count = %d, want 0 for an unresolved terminal review", checks)
	}
	if r := healthState(c, dev.ID, "codex"); r.Kind != ErrKindTerminalReview || r.State != HealthBlocked || !r.TerminalReviewNoticeActive {
		t.Fatalf("periodic check changed the review block: %+v", r)
	}

	out, _ := c.CheckMachine(ctx, dev, HealthConfig{}, false, "codex")
	if checks != 1 || len(out) != 1 || out[0].State != HealthOK {
		t.Fatalf("explicit targeted check: checks=%d records=%+v, want one passing recovery", checks, out)
	}
	if r := healthState(c, dev.ID, "codex"); r.State != HealthOK || r.Kind != "" || r.TerminalReviewNoticeActive {
		t.Fatalf("explicit check did not finish the review occurrence: %+v", r)
	}

	recordHooksReviewStart(c, ctx, dev.ID, "codex")
	c.RecordStartSuccess(ctx, dev.ID, "codex")
	if r := healthState(c, dev.ID, "codex"); r.State != HealthOK || r.Kind != "" || r.TerminalReviewNoticeActive {
		t.Fatalf("successful real start did not clear the review block: %+v", r)
	}
}
