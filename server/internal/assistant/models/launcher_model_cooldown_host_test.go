package models

import (
	"cmp"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestAGYQuotaCooldownAndManualResetRecovery(t *testing.T) {
	t.Run("past-estimate", func(t *testing.T) {
		s, f := launcherHealthHub(t)
		f.hello.Agents.LauncherHealth.Enabled = nil
		f.launcherList = append(f.launcherList, agyRuntimeLauncher)
		reset := time.Now().Add(-time.Hour)
		s.RecordHealth(t.Context(), "l4", "agy", HealthResult{Agent: "agy", Model: "gemini-4-carbon", Kind: ErrKindUsageLimit, Err: "usage limit reached", ResetsAt: &reset, Source: HealthSourceSession})
		f.checks["l4/agy"] = proto.LauncherCheck{OK: true, Agent: "agy", Model: "gemini-4-carbon"}
		s.HealthRound(t.Context(), true)
		if n := checkedCount(f, "l4/agy"); n != 0 {
			t.Fatalf("probe during cooldown: %d", n)
		}
		h := healthState(s, "l4", "agy")
		if _, blocked := h.AgyModelQuota("gemini-4-carbon"); !blocked {
			t.Fatal("estimate alone cleared quota")
		}
		editHealth(s, "l4", "agy", func(h *LauncherHealth) {
			c := h.ModelCooldowns["model:gemini-4-carbon"]
			c.CheckedAt = time.Now().Add(-AgyQuotaCooldownInitial - time.Second)
			h.ModelCooldowns["model:gemini-4-carbon"] = c
		})
		s.HealthRound(t.Context(), true)
		if n := checkedCount(f, "l4/agy"); n != 1 {
			t.Fatalf("due cooldown probe count: %d", n)
		}
		if h = healthState(s, "l4", "agy"); h.State != HealthOK || len(h.ModelCooldowns) != 0 {
			t.Fatalf("successful call after past estimate did not recover: %+v", h)
		}
	})

	t.Run("future-estimate-defers-periodic-probe-until-reset", func(t *testing.T) {
		s, f := launcherHealthHub(t)
		f.hello.Agents.LauncherHealth.Enabled = nil
		f.launcherList = append(f.launcherList, agyRuntimeLauncher)
		reset := time.Now().Add(48 * time.Hour)
		s.RecordHealth(t.Context(), "l4", "agy", HealthResult{Agent: "agy", Model: "gemini-4-carbon", Kind: ErrKindUsageLimit, Err: "usage limit reached", ResetsAt: &reset, Source: HealthSourceSession})
		s.CacheLauncherModelRows(t.Context(), "l4", "agy", []proto.AgentModel{{ID: "gemini-4-carbon"}, {ID: "gemini-4-neon-high", Default: true}})
		f.checks["l4/agy"] = proto.LauncherCheck{OK: true, Agent: "agy", Model: "gemini-4-neon-high"}
		s.HealthRound(t.Context(), true)
		if n := checkedCount(f, "l4/agy"); n != 0 {
			t.Fatalf("probe during cooldown: %d", n)
		}
		editHealth(s, "l4", "agy", func(h *LauncherHealth) {
			c := h.ModelCooldowns["model:gemini-4-carbon"]
			c.CheckedAt = time.Now().Add(-agyQuotaCooldownMax - time.Minute)
			h.ModelCooldowns["model:gemini-4-carbon"] = c
		})
		s.HealthRound(t.Context(), true)
		if n := checkedCount(f, "l4/agy"); n != 0 {
			t.Fatalf("periodic round probed before future reset: %d", n)
		}
		// A manual whole-channel check before reset verifies an unaffected model. The limited model stays blocked.
		s.CheckMachine(t.Context(), f.devices[1], s.HealthConfig(t.Context()), false, "agy")
		if n := checkedCount(f, "l4/agy"); n != 1 {
			t.Fatalf("manual probe count: %d", n)
		}
		if h := healthState(s, "l4", "agy"); h.State != HealthFailing || len(h.LimitModels) != 1 {
			t.Fatalf("healthy sibling probe unexpectedly cleared model quota: %+v", h)
		}
		if _, blocked := s.ModelQuotaUnavailable(t.Context(), "l4", "agy", "gemini-4-carbon"); !blocked {
			t.Fatal("limited model was admitted after a sibling-only successful probe")
		}
	})
}

func TestAGYQuotaCooldownBackoffIsBoundedAndModelSpecific(t *testing.T) {
	s, _ := launcherHealthHub(t)
	ctx := t.Context()
	fail := HealthResult{Agent: "agy", Model: "gemini-4-carbon", Kind: ErrKindUsageLimit, Err: "usage limit reached", Source: HealthSourceCheck}
	for _, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		h := s.RecordHealth(ctx, "l4", "agy", fail)
		c := h.ModelCooldowns["model:gemini-4-carbon"]
		if c.Delay() != want {
			t.Fatalf("cooldown %s, want %s", c.Delay(), want)
		}
		if _, due := h.AgyQuotaProbe(c.CheckedAt.Add(want - time.Nanosecond)); due {
			t.Fatal("cooldown ended early")
		}
		if model, due := h.AgyQuotaProbe(c.CheckedAt.Add(want)); !due || model != "gemini-4-carbon" {
			t.Fatal("cooldown did not become due")
		}
	}
	before := healthState(s, "l4", "agy").ModelCooldowns["model:gemini-4-carbon"]
	s.RecordHealth(ctx, "l4", "agy", HealthResult{Ok: true, Agent: "agy", Model: "gemini-4-neon-high", Source: HealthSourceSession})
	after := healthState(s, "l4", "agy").ModelCooldowns["model:gemini-4-carbon"]
	if after != before {
		t.Fatal("healthy model postponed another model's cooldown")
	}
	s.RecordHealth(ctx, "l4", "agy", HealthResult{Ok: true, Agent: "agy", Model: "gemini-4-carbon", Source: HealthSourceSession})
	h := healthState(s, "l4", "agy")
	if _, blocked := h.AgyModelQuota("gemini-4-carbon"); blocked || h.State != HealthOK {
		t.Fatal("successful call during cooldown did not recover")
	}
}

func TestAGYSessionQuotaPastEstimateIsNotDiscarded(t *testing.T) {
	s, _ := launcherHealthHub(t)
	reset := time.Now().Add(-time.Hour)
	sess := proto.Session{Launcher: "agy", Agent: "agy", Model: "carbon", UpdatedAt: time.Now().Add(-time.Hour), TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: "usage limit reached", TurnErrorResetsAt: &reset}
	s.RecordLauncherSessionLimit(t.Context(), "l4", sess)
	h := healthState(s, "l4", "agy")
	if _, blocked := h.AgyModelQuota("carbon"); !blocked {
		t.Fatal("past estimate discarded actual failure")
	}
	if _, due := h.AgyQuotaProbe(time.Now()); !due {
		t.Fatal("old failure received a fresh cooldown on discovery")
	}
}

func TestAGYQuotaCooldownWakesAtBoundaryInsteadOfNextGeneralTick(t *testing.T) {
	s, _ := launcherHealthHub(t)
	now := time.Now()
	s.RecordHealth(t.Context(), "l4", "agy", HealthResult{Agent: "agy", Model: "carbon", Kind: ErrKindUsageLimit, Err: "usage limit reached"})
	editHealth(s, "l4", "agy", func(h *LauncherHealth) {
		c := h.ModelCooldowns["model:carbon"]
		c.CheckedAt = now.Add(-AgyQuotaCooldownInitial + 20*time.Second)
		h.ModelCooldowns["model:carbon"] = c
	})
	if wait := s.HealthRoundDelay(now, DefaultHealthInterval); wait != 20*time.Second {
		t.Fatalf("wake delay %s, want cooldown boundary in 20s", wait)
	}
}

func TestAGYQuotaRecoveryForExplicitLauncher(t *testing.T) {
	for _, source := range []string{"builtin", "zshrc", "path"} {
		t.Run(source, func(t *testing.T) {
			s, f := launcherHealthHub(t)
			ctx := t.Context()
			const high = "gemini-4-neon-high"
			f.hello.Agents.LauncherHealth.Enabled = nil
			f.launcherList = []proto.Launcher{agyRuntimeLauncher, {Name: "agy-work", Agent: "agy", Source: source, BuiltinCompanion: source == "builtin"}}
			reset := time.Now().Add(-4 * time.Hour)
			s.RecordHealth(ctx, "l4", "agy-work", HealthResult{Agent: "agy", Model: high, Kind: ErrKindUsageLimit, Err: "usage limit reached", At: reset.Add(-time.Hour), ResetsAt: &reset})
			editHealth(s, "l4", "agy-work", func(h *LauncherHealth) {
				h.Fails = 47
				h.ModelCooldowns["model:"+high] = modelQuotaCooldown{Failures: 47, CheckedAt: h.CheckedAt}
			})
			s.RecordHealth(ctx, "l4", "agy", HealthResult{Agent: "agy", Ok: true, Model: high})
			f.checks["l4/agy-work"] = proto.LauncherCheck{OK: true, Agent: "agy"}
			s.HealthRound(ctx, true)
			if checkedCount(f, "l4/agy-work") != 1 || checkedCount(f, "l4/agy") != 0 {
				t.Fatalf("expected only the explicit launcher to be checked: %v", checkedNow(f))
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "l4", "agy-work", high); !blocked {
				t.Fatal("another launcher or an unidentified model cleared the limit")
			}
			catalog := proto.LauncherModels{Agent: "agy", Models: []proto.AgentModel{{ID: "high", Resolved: high}, {ID: "low"}}}
			limits, pending := s.LauncherModelQuotaView(ctx, "l4", "agy-work", catalog)
			if len(limits) != 1 || len(pending) != 1 || pending[0] != "high" {
				t.Fatalf("overdue alias: limits=%v pending=%v", limits, pending)
			}
			f.checks["l4/agy-work"] = proto.LauncherCheck{Agent: "agy", Model: high, Error: "Individual quota reached."}
			s.HealthRound(ctx, true)
			limits, pending = s.LauncherModelQuotaView(ctx, "l4", "agy-work", catalog)
			if len(limits) != 1 || len(pending) != 0 {
				t.Fatalf("fresh rejection should confirm exhaustion: limits=%v pending=%v", limits, pending)
			}
			editHealth(s, "l4", "agy-work", func(h *LauncherHealth) {
				cooldown := h.ModelCooldowns["model:"+high]
				cooldown.CheckedAt = time.Now().Add(-agyQuotaCooldownMax)
				h.ModelCooldowns["model:"+high] = cooldown
			})
			f.checks["l4/agy-work"] = proto.LauncherCheck{OK: true, Agent: "agy", Model: high}
			s.HealthRound(ctx, true)
			if _, blocked := s.ModelQuotaUnavailable(ctx, "l4", "agy-work", high); blocked {
				t.Fatal("exact model success did not clear the limit")
			}
		})
	}
}

func TestAGYPeriodicCheckSkipsDistantResetAndWholeChannelRetestDoesNotBypassIt(t *testing.T) {
	s, f := launcherHealthHub(t)
	ctx := t.Context()
	f.hello.Agents.LauncherHealth.Enabled = nil
	f.launcherList = append(f.launcherList, agyRuntimeLauncher)
	distantReset := time.Now().UTC().Add(72 * time.Hour)
	s.RecordHealth(ctx, "l4", "agy", HealthResult{
		Agent:    "agy",
		Model:    "claude-opus-4-6-thinking",
		Kind:     ErrKindUsageLimit,
		Err:      "Third-party quota reached. Resets in 72h.",
		ResetsAt: &distantReset,
		Source:   HealthSourceSession,
	})
	// First round brings l4 into online state while evidence is fresh (< HealthOnlineRecheck).
	s.HealthRound(ctx, true)
	if n := checkedCount(f, "l4/agy"); n != 0 {
		t.Fatalf("fresh round probed distant-reset agy: %d", n)
	}

	// Age cooldown past 30m steady-state backoff while reset is still 72h away: periodic round must skip.
	ago := time.Now().UTC().Add(-45 * time.Minute)
	editHealth(s, "l4", "agy", func(h *LauncherHealth) {
		h.CheckedAt = ago
		h.Fails = 8
		h.ModelCooldowns["model:claude-opus-4-6-thinking"] = modelQuotaCooldown{Failures: 8, CheckedAt: ago}
	})
	f.checks["l4/agy"] = proto.LauncherCheck{OK: false, Agent: "agy", Model: "claude-opus-4-6-thinking", Error: "Third-party quota reached. Resets in 72h."}
	s.HealthRound(ctx, true)
	if n := checkedCount(f, "l4/agy"); n != 0 {
		t.Fatalf("periodic round probed agy despite 72h future limit_resets: probes=%d", n)
	}

	// Without a cached unaffected model, manual whole-channel Test again cannot prove the channel without
	// spending the known limited model's request, so it replays the record and does not increment fails.
	dev := f.devices[1]
	if dev.ID != "l4" {
		t.Fatalf("fixture device[1] = %q, want l4", dev.ID)
	}
	s.CheckMachine(ctx, dev, s.HealthConfig(ctx), false, "agy")
	if n := checkedCount(f, "l4/agy"); n != 0 {
		t.Fatalf("manual single-launcher check probes = %d, want 0", n)
	}

	// Forced machine-wide check (POST /api/v1/launchers/health/check sets cfg.Interval=0) follows the same rule.
	forcedCfg := s.HealthConfig(ctx)
	forcedCfg.Interval = 0
	s.CheckMachine(ctx, dev, forcedCfg, false, "")
	if n := checkedCount(f, "l4/agy"); n != 0 {
		t.Fatalf("forced machine-wide check probes = %d, want 0", n)
	}

	// Once reset + LimitContinueAfter has elapsed, periodic round probes and recovers on passing check.
	expiredReset := time.Now().UTC().Add(-2 * time.Minute)
	editHealth(s, "l4", "agy", func(h *LauncherHealth) {
		h.CheckedAt = ago
		h.ResetsAt = &expiredReset
		h.LimitResets["model:claude-opus-4-6-thinking"] = expiredReset
		h.ModelCooldowns["model:claude-opus-4-6-thinking"] = modelQuotaCooldown{Failures: 8, CheckedAt: ago}
	})
	f.checks["l4/agy"] = proto.LauncherCheck{OK: true, Agent: "agy", Model: "claude-opus-4-6-thinking"}
	s.HealthRound(ctx, true)
	if n := checkedCount(f, "l4/agy"); n != 1 {
		t.Fatalf("post-reset periodic round probes = %d, want 1", n)
	}
	if h := healthState(s, "l4", "agy"); h.State != HealthOK || len(h.LimitModels) != 0 {
		t.Fatalf("post-reset passing probe did not clear quota: %+v", h)
	}

	// Managed AGY setup change (e.g. new key/env) drops stale per-model quota limits immediately.
	s.RecordHealth(ctx, "l4", "agy-managed", HealthResult{
		Agent:    "agy",
		Model:    "claude-opus-4-6-thinking",
		Kind:     ErrKindUsageLimit,
		Err:      "Third-party quota reached. Resets in 72h.",
		ResetsAt: &distantReset,
		Source:   HealthSourceSession,
	})
	s.forgetLauncherFailures(ctx, "agy-managed")
	if h, ok := s.LauncherHealth(ctx, "l4", "agy-managed"); ok && h.State != HealthOK {
		t.Fatalf("forgetLauncherFailures kept managed AGY quota record after setup change: %+v", h)
	}
}

func TestAGYWholeChannelRetestDoesNotSpendUnexpiredModelQuota(t *testing.T) {
	ctx := t.Context()
	const limited = "claude-opus-5-5-high"
	const healthy = "gemini-4-neon-high"
	distantReset := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Second)

	newFixture := func(t *testing.T, catalog []proto.AgentModel) (*Component, *serviceHost) {
		t.Helper()
		s, f := launcherHealthHub(t)
		f.hello.Agents.LauncherHealth.Enabled = nil
		f.launcherList = append(f.launcherList, agyRuntimeLauncher)
		s.CacheLauncherModelRows(ctx, "l4", "agy", catalog)
		s.RecordHealth(ctx, "l4", "agy", HealthResult{
			Agent: "agy", Model: limited, Kind: ErrKindUsageLimit,
			Err: "Third-party quota reached. Resets in 72h.", ResetsAt: &distantReset,
			Source: HealthSourceSession, At: time.Now().UTC().Add(-time.Hour),
		})
		editHealth(s, "l4", "agy", func(h *LauncherHealth) {
			h.Fails = 221
			h.CheckedAt = time.Now().UTC().Add(-time.Hour)
			h.ModelCooldowns["model:"+limited] = modelQuotaCooldown{Failures: 221, CheckedAt: h.CheckedAt}
		})
		return s, f
	}

	t.Run("cached healthy model verifies channel without clearing limited model", func(t *testing.T) {
		s, f := newFixture(t, []proto.AgentModel{{ID: limited}, {ID: healthy, Default: true}})
		var mu sync.Mutex
		var requested []string
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, raw json.RawMessage) (any, error) {
			var p struct {
				Model string `json:"model"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Error(err)
			}
			mu.Lock()
			requested = append(requested, p.Model)
			mu.Unlock()
			return proto.LauncherCheck{OK: true, Agent: "agy", Model: healthy}, nil
		})
		before := healthState(s, "l4", "agy")
		dev := f.devices[1]
		out, _ := s.CheckMachine(ctx, dev, s.HealthConfig(ctx), false, "agy")
		if len(out) != 1 {
			t.Fatalf("manual whole-channel check returned %d records, want 1", len(out))
		}
		mu.Lock()
		gotModels := append([]string(nil), requested...)
		mu.Unlock()
		if len(gotModels) != 1 || gotModels[0] != healthy {
			t.Fatalf("probe models = %v, want only %q", gotModels, healthy)
		}
		after := healthState(s, "l4", "agy")
		if after.Fails != before.Fails || len(after.LimitModels) != 1 || after.LimitModels[0] != "model:"+limited {
			t.Fatalf("limited evidence or fails changed: before=%+v after=%+v", before, after)
		}
		if reset, ok := after.LimitResets["model:"+limited]; !ok || !reset.Equal(distantReset) {
			t.Fatalf("limited reset changed: %v (want %v)", after.LimitResets, distantReset)
		}
		if _, blocked := after.AgyModelQuota(limited); !blocked {
			t.Fatal("healthy sibling success cleared the limited model")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "l4", "agy", limited); !blocked {
			t.Fatal("model admission no longer blocks the exhausted model")
		}
	})

	t.Run("no safe candidate returns existing record without request or fails increment", func(t *testing.T) {
		s, f := newFixture(t, nil)
		f.launcherList = []proto.Launcher{agyRuntimeLauncher}
		var probes int
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, raw json.RawMessage) (any, error) {
			var p struct {
				Name  string `json:"name"`
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &p)
			if p.Name == "agy" {
				probes++
			}
			return proto.LauncherCheck{OK: false, Agent: "agy", Model: p.Model, Error: "Third-party quota reached."}, nil
		})
		before := healthState(s, "l4", "agy")
		for _, only := range []string{"agy", ""} {
			cfg := s.HealthConfig(ctx)
			cfg.Interval = 0
			out, _ := s.CheckMachine(ctx, f.devices[1], cfg, false, only)
			var agyOut []LauncherHealth
			for _, rec := range out {
				if rec.Launcher == "agy" {
					agyOut = append(agyOut, rec)
				}
			}
			if len(agyOut) != 1 || agyOut[0].Fails != before.Fails {
				t.Fatalf("only=%q: agy out=%+v (all=%d), want original record with fails=%d", only, agyOut, len(out), before.Fails)
			}
		}
		if probes != 0 {
			t.Fatalf("probes = %d, want 0 for a future-reset limited model with no known healthy target", probes)
		}
		after := healthState(s, "l4", "agy")
		if after.Fails != 221 || !after.CheckedAt.Equal(before.CheckedAt) || !after.LimitResets["model:"+limited].Equal(distantReset) {
			t.Fatalf("deferred retest mutated quota evidence: before=%+v after=%+v", before, after)
		}
	})

	t.Run("explicit model request and due recovery still probe that model", func(t *testing.T) {
		s, f := newFixture(t, nil)
		var requested []string
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, raw json.RawMessage) (any, error) {
			var p struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &p)
			requested = append(requested, p.Model)
			return proto.LauncherCheck{OK: true, Agent: "agy", Model: p.Model}, nil
		})
		s.RecheckLauncherNow(ctx, "l4", "agy")
		// The generic recheck intentionally keeps its legacy model selection; explicit model admission is the
		// model-targeted path and must still issue its request immediately.
		if len(requested) != 0 {
			t.Fatalf("generic recheck unexpectedly probed before reset: %v", requested)
		}
		s.recheckAgyModelQuotaNow(ctx, "l4", "agy", "model:"+limited, limited)
		if len(requested) != 1 || requested[0] != limited {
			t.Fatalf("explicit model probes = %v, want [%s]", requested, limited)
		}
		if h := healthState(s, "l4", "agy"); len(h.LimitModels) != 0 || h.Fails != 0 {
			t.Fatalf("explicit passing model probe did not recover: %+v", h)
		}
	})

	t.Run("manual health APIs replay the record without a probe", func(t *testing.T) {
		s, f := newFixture(t, nil)
		before := healthState(s, "l4", "agy")
		for _, path := range []string{
			"/api/v1/launchers/health/check?machine=l4&launcher=agy",
			"/api/v1/execution/health/check?machine=l4&channel=native:agy",
		} {
			var response executionHealthResponse
			if err := json.Unmarshal(postJSON(t, s, path), &response); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if len(response.Records) != 1 || response.Records[0].Fails != before.Fails {
				t.Fatalf("%s returned %+v, want original record with fails=%d", path, response.Records, before.Fails)
			}
		}
		if n := checkedCount(f, "l4/agy"); n != 0 {
			t.Fatalf("manual APIs sent %d probes, want 0", n)
		}
	})

	t.Run("window alias of limited default is not selected as a safe probe", func(t *testing.T) {
		s, f := newFixture(t, []proto.AgentModel{{ID: limited + "[1m]", Default: true}, {ID: healthy}})
		var requested string
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, raw json.RawMessage) (any, error) {
			var p struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &p)
			requested = p.Model
			return proto.LauncherCheck{OK: true, Agent: "agy", Model: p.Model}, nil
		})
		s.CheckMachine(ctx, f.devices[1], s.HealthConfig(ctx), false, "agy")
		if requested != healthy {
			t.Fatalf("probe model = %q, want unaffected non-default %q", requested, healthy)
		}
		if h := healthState(s, "l4", "agy"); !h.AgyQuota() || h.Fails != 221 {
			t.Fatalf("safe sibling probe changed limited quota/fails: %+v", h)
		}
	})

	t.Run("fresh launcher listing inside cache window reveals account switch and recovers", func(t *testing.T) {
		s, f := newFixture(t, nil)
		oldScope := proto.RuntimeAccountQuotaScope("agy", "agy", "account-a")
		newScope := proto.RuntimeAccountQuotaScope("agy", "agy", "account-b")
		editHealth(s, "l4", "agy", func(h *LauncherHealth) {
			h.QuotaScope, h.AccountScope = oldScope, oldScope
		})
		f.launcherList = []proto.Launcher{{Name: "agy", Agent: "agy", Source: "antigravity", Assistant: true, QuotaScope: oldScope}}
		if _, _, _, err := s.MachineLaunchersOn(ctx, "l4", ""); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.launcherList[0].QuotaScope = newScope
		f.mu.Unlock()
		f.checks["l4/agy"] = proto.LauncherCheck{OK: true, Agent: "agy", Model: healthy}

		s.CheckMachine(ctx, f.devices[1], s.HealthConfig(ctx), false, "agy")
		if n := checkedCount(f, "l4/agy"); n != 1 {
			t.Fatalf("checks after account switch = %d, want 1", n)
		}
		h := healthState(s, "l4", "agy")
		if h.State != HealthOK || h.Fails != 0 || len(h.LimitModels) != 0 || h.QuotaScope != newScope {
			t.Fatalf("account switch was not cleared and recovered: %+v", h)
		}
		f.mu.Lock()
		refreshedLists := 0
		for _, call := range f.calls {
			if call.Method != assistantwire.DeviceLaunchersList {
				continue
			}
			var params map[string]any
			_ = json.Unmarshal(call.Params, &params)
			if params["refresh"] == true {
				refreshedLists++
			}
		}
		f.mu.Unlock()
		if refreshedLists == 0 {
			t.Fatal("manual retest did not force a fresh launcher-list account read")
		}
	})
}

func TestAGYProbeDeferralGatePreservesQuotaAndRejectsLimitedAliasesRapid(t *testing.T) {
	ctx := t.Context()
	rapid.Check(t, func(rt *rapid.T) {
		s, f := launcherHealthHub(t)
		f.launcherList = append(f.launcherList, agyRuntimeLauncher)

		// A small synthetic catalog keeps alias/window matching fast while exercising every row shape.
		pool := []string{"carbon", "neon", "hydrogen", "helium", "oxygen"}
		limitedIDs := rapid.SliceOfN(rapid.SampledFrom(pool), 1, 3).Draw(rt, "limitedModels")
		slices.SortFunc(limitedIDs, cmp.Compare[string])
		limitedIDs = slices.Compact(limitedIDs)

		const resetHours = 72
		distantReset := time.Now().UTC().Add(resetHours * time.Hour).Truncate(time.Second)
		s.RecordHealth(ctx, "l4", "agy", HealthResult{
			Agent:    "agy",
			Model:    limitedIDs[0],
			Kind:     ErrKindUsageLimit,
			Err:      "Third-party quota reached. Resets in 72h.",
			ResetsAt: &distantReset,
			Source:   HealthSourceSession,
			At:       time.Now().UTC().Add(-time.Hour),
		})
		editHealth(s, "l4", "agy", func(h *LauncherHealth) {
			h.Fails = 221
			h.CheckedAt = time.Now().UTC().Add(-time.Hour)
			h.LimitModels = make([]string, 0, len(limitedIDs))
			h.LimitResets = map[string]time.Time{}
			for _, id := range limitedIDs {
				key := "model:" + id
				h.LimitModels = append(h.LimitModels, key)
				h.LimitResets[key] = distantReset
				h.ModelCooldowns["model:"+id] = modelQuotaCooldown{Failures: 221, CheckedAt: h.CheckedAt}
			}
		})

		rowCount := rapid.IntRange(1, len(pool)).Draw(rt, "catalogRows")
		rows := make([]proto.AgentModel, 0, rowCount)
		blocked := func(id string) bool {
			for _, limited := range limitedIDs {
				if proto.SameLauncherModel(id, limited) {
					return true
				}
			}
			return false
		}
		for i := range rowCount {
			id := pool[i]
			row := proto.AgentModel{ID: id}
			if rapid.Bool().Draw(rt, "alias_"+id) {
				row.Aliases = []string{"alias-" + id}
				if rapid.Bool().Draw(rt, "alias_limited_"+id) {
					row.Aliases = append(row.Aliases, limitedIDs[i%len(limitedIDs)])
				}
			}
			if rapid.Bool().Draw(rt, "default_"+id) {
				row.Default = true
			}
			rows = append(rows, row)
		}
		s.CacheLauncherModelRows(ctx, "l4", "agy", rows)

		wantSafe := ""
		for _, wantDefault := range []bool{true, false} {
			for _, row := range rows {
				if row.Default != wantDefault || blocked(row.ID) {
					continue
				}
				if slices.ContainsFunc(row.Aliases, blocked) {
					continue
				}
				wantSafe = row.ID
				break
			}
			if wantSafe != "" {
				break
			}
		}

		var mu sync.Mutex
		var requested []string
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, raw json.RawMessage) (any, error) {
			var params struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &params)
			mu.Lock()
			requested = append(requested, params.Model)
			mu.Unlock()
			return proto.LauncherCheck{OK: true, Agent: "agy", Model: params.Model}, nil
		})

		before := healthState(s, "l4", "agy")
		beforeChecks := checkedCount(f, "l4/agy")
		res, got := s.ProbeLauncherHealth(ctx, "l4", "agy")
		if !got {
			rt.Fatal("ProbeLauncherHealth did not return an observed result")
		}

		mu.Lock()
		gotRequested := append([]string(nil), requested...)
		mu.Unlock()
		after := healthState(s, "l4", "agy")

		if wantSafe == "" {
			if !res.quotaDeferred {
				rt.Fatalf("expected no-target quota deferral; model=%q requested=%v", res.Model, gotRequested)
			}
			if len(gotRequested) != 0 || checkedCount(f, "l4/agy") != beforeChecks {
				rt.Fatalf("deferred gate sent a check: requested=%v checks before=%d after=%d", gotRequested, beforeChecks, checkedCount(f, "l4/agy"))
			}
			if after.Fails != before.Fails || !after.CheckedAt.Equal(before.CheckedAt) ||
				!slices.Equal(after.LimitModels, before.LimitModels) ||
				!mapsEqualTime(after.LimitResets, before.LimitResets) {
				rt.Fatalf("deferred gate changed quota evidence: before=%+v after=%+v", before, after)
			}
			return
		}

		if res.quotaDeferred || len(gotRequested) != 1 || gotRequested[0] != wantSafe {
			rt.Fatalf("safe candidate gate: deferred=%v requested=%v want=%q", res.quotaDeferred, gotRequested, wantSafe)
		}
		if blocked(gotRequested[0]) {
			rt.Fatalf("probe selected limited alias/model %q from catalog %+v", gotRequested[0], rows)
		}
		// The probe itself does not record a result; the caller does. The observed snapshot must still preserve evidence.
		if !slices.Equal(after.LimitModels, before.LimitModels) || after.Fails != before.Fails {
			rt.Fatalf("safe probe changed quota evidence before RecordHealth: before=%+v after=%+v", before, after)
		}
	})
}

func mapsEqualTime(a, b map[string]time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if got, ok := b[k]; !ok || !got.Equal(v) {
			return false
		}
	}
	return true
}
