package models

import (
	"testing"
	"time"
)

func TestAGYQuotaWarningRecordsModelResetAndCooldown(t *testing.T) {
	for _, line := range []string{
		"⚠ " + agyThirdPartyQuotaWords,
		"⚠️ RESOURCE_EXHAUSTED (code 429): " + agyThirdPartyQuotaWords,
		"⚠ Individual quota reached. Resets in 5h38m11s.",
	} {
		t.Run(line, func(t *testing.T) {
			host := newHealthCleanupHost(t)
			at := time.Now().UTC().Truncate(time.Second)
			const model = "claude-sonnet"
			New(host).RecordHealth(t.Context(), "worker", "agy", HealthResult{
				Agent: "agy", Model: model, Err: line, At: at, Source: HealthSourceCheck,
			})
			h, ok := New(host).LauncherHealth(t.Context(), "worker", "agy")
			if !ok || !h.AgyQuota() || h.RepairNow() {
				t.Fatalf("expected a recorded usage limit with no repair, got %+v", h)
			}
			wantReset := at.Add(5*time.Hour + 38*time.Minute + 11*time.Second)
			if reset, limited := h.AgyModelQuota(model); !limited || reset == nil || !reset.Equal(wantReset) {
				t.Fatalf("model quota = (%v, %v), want (%v, true)", reset, limited, wantReset)
			}
			if _, limited := h.AgyModelQuota("gemini"); limited {
				t.Fatal("quota warning disabled a sibling model")
			}
			cooldown := h.ModelCooldowns["model:"+model]
			if cooldown.Failures != 1 || !cooldown.CheckedAt.Equal(at) || cooldown.Delay() != AgyQuotaCooldownInitial {
				t.Fatalf("unexpected first cooldown: %+v", cooldown)
			}
		})
	}
}

func TestAGYQuotaCooldownChoosesEarliestDueModel(t *testing.T) {
	now := time.Now()
	reset := now.Add(48 * time.Hour)
	h := LauncherHealth{
		Launcher:    "agy",
		Agent:       "agy",
		Kind:        ErrKindUsageLimit,
		State:       HealthFailing,
		CheckedAt:   now,
		LimitModels: []string{"model:carbon", "model:hydrogen"},
		LimitResets: map[string]time.Time{"model:carbon": reset},
		ModelCooldowns: map[string]modelQuotaCooldown{
			"model:carbon":   {Failures: 4, CheckedAt: now.Add(-time.Hour)},
			"model:hydrogen": {Failures: 1, CheckedAt: now.Add(-16 * time.Minute)},
		},
	}
	if model, due := h.AgyQuotaProbe(now); !due || model != "hydrogen" {
		t.Fatalf("probe=%q due=%v, want hydrogen/true", model, due)
	}
}

func TestAGYStaleUsageLimitFoldUpdatesModelCooldown(t *testing.T) {
	host := newHealthCleanupHost(t)
	host.standalone = true
	c := New(host)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	t0 := now.Add(-6 * time.Minute)
	t1 := now.Add(-2 * time.Minute)
	t2 := now.Add(-1 * time.Minute)

	first := c.RecordHealth(ctx, "worker", "agy", HealthResult{
		Agent: "agy", Model: "model-a", Err: "usage limit reached", At: t0, Source: HealthSourceCheck,
	})
	obs := first

	// Another model updates the record while model-a's recovery probe is in flight, advancing Rev.
	c.RecordHealth(ctx, "worker", "agy", HealthResult{
		Agent: "agy", Model: "model-b", Err: "usage limit reached", At: t1, Source: HealthSourceSession,
	})

	// Stale probe for already-limited model-a fails again with ErrKindUsageLimit.
	afterA := c.RecordHealth(ctx, "worker", "agy", HealthResult{
		Agent: "agy", Model: "model-a", Err: "usage limit reached", At: t2, Source: HealthSourceCheck, Observed: &obs,
	})
	cdA, ok := afterA.ModelCooldowns["model:model-a"]
	if !ok || cdA.Failures != 2 || !cdA.CheckedAt.Equal(t2) {
		t.Fatalf("stale model-a cooldown = (%+v, %v), want Failures=2 CheckedAt=%v", cdA, ok, t2)
	}
	if model, due := afterA.AgyQuotaProbe(t2); due {
		t.Fatalf("expected model-a to back off after stale usage-limit failure, got due model=%q", model)
	}

	// Stale probe for a newly limited model-c folds into LimitModels and initializes its ModelCooldowns entry.
	afterC := c.RecordHealth(ctx, "worker", "agy", HealthResult{
		Agent: "agy", Model: "model-c", Err: "usage limit reached", At: t2, Source: HealthSourceCheck, Observed: &obs,
	})
	cdC, ok := afterC.ModelCooldowns["model:model-c"]
	if !ok || cdC.Failures != 1 || !cdC.CheckedAt.Equal(t2) {
		t.Fatalf("stale model-c cooldown = (%+v, %v), want Failures=1 CheckedAt=%v", cdC, ok, t2)
	}

	// An older out-of-order stale failure must not rewind model-a's newer cooldown timestamp.
	afterOld := c.RecordHealth(ctx, "worker", "agy", HealthResult{
		Agent: "agy", Model: "model-a", Err: "usage limit reached", At: t0, Source: HealthSourceCheck, Observed: &obs,
	})
	if got := afterOld.ModelCooldowns["model:model-a"]; got.Failures != 2 || !got.CheckedAt.Equal(t2) {
		t.Fatalf("out-of-order stale failure mutated newer cooldown: %+v", got)
	}
}

func TestAGYHealthRoundDelayMatchesAgyQuotaProbe(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("missing cooldown entry in LimitFamilies is scheduled", func(t *testing.T) {
		host := newHealthCleanupHost(t)
		host.standalone = true
		c := New(host)
		checkedAt := now.Add(-AgyQuotaCooldownInitial + 30*time.Second)
		c.health.Mu.Lock()
		c.health.Loaded = true
		c.health.Recs = map[string]*LauncherHealth{
			ChannelHealthKey("worker", "native:agy"): {
				Machine:     "worker",
				Launcher:    "agy",
				Channel:     "native:agy",
				Agent:       "agy",
				State:       HealthFailing,
				Kind:        ErrKindUsageLimit,
				CheckedAt:   checkedAt,
				Fails:       4,
				LimitModels: []string{"model:carbon", "model:hydrogen"},
				ModelCooldowns: map[string]modelQuotaCooldown{
					"model:carbon": {Failures: 4, CheckedAt: now},
				},
			},
		}
		c.health.Mu.Unlock()

		if wait := c.HealthRoundDelay(now, DefaultHealthInterval); wait != 30*time.Second {
			t.Fatalf("HealthRoundDelay = %v, want 30s for unrecorded model:hydrogen", wait)
		}
	})

	t.Run("orphan ModelCooldowns entry not in LimitFamilies is ignored", func(t *testing.T) {
		host := newHealthCleanupHost(t)
		host.standalone = true
		c := New(host)
		c.health.Mu.Lock()
		c.health.Loaded = true
		c.health.Recs = map[string]*LauncherHealth{
			ChannelHealthKey("worker", "native:agy"): {
				Machine:     "worker",
				Launcher:    "agy",
				Channel:     "native:agy",
				Agent:       "agy",
				State:       HealthFailing,
				Kind:        ErrKindUsageLimit,
				CheckedAt:   now,
				Fails:       3,
				LimitModels: []string{"model:carbon"},
				ModelCooldowns: map[string]modelQuotaCooldown{
					"model:carbon": {Failures: 3, CheckedAt: now},
					"model:stale":  {Failures: 1, CheckedAt: now.Add(-AgyQuotaCooldownInitial + 20*time.Second)},
				},
			},
		}
		c.health.Mu.Unlock()

		if wait := c.HealthRoundDelay(now, DefaultHealthInterval); wait != HealthTick {
			t.Fatalf("HealthRoundDelay = %v, want HealthTick (%v), ignoring orphan cooldown", wait, HealthTick)
		}
	})

	t.Run("non-model family without ModelCooldowns uses Fails backoff like AgyQuotaProbe", func(t *testing.T) {
		host := newHealthCleanupHost(t)
		host.standalone = true
		c := New(host)
		checkedAt := now.Add(-AgyQuotaCooldownInitial + 30*time.Second)
		rec := &LauncherHealth{
			Machine:     "worker",
			Launcher:    "agy",
			Channel:     "native:agy",
			Agent:       "agy",
			State:       HealthFailing,
			Kind:        ErrKindUsageLimit,
			CheckedAt:   checkedAt,
			Fails:       3, // 20m backoff -> next probe at checkedAt + 20m = now + 15m30s (> HealthTick)
			LimitModels: []string{"opus"},
		}
		c.health.Mu.Lock()
		c.health.Loaded = true
		c.health.Recs = map[string]*LauncherHealth{
			ChannelHealthKey("worker", "native:agy"): rec,
		}
		c.health.Mu.Unlock()

		if _, due := rec.AgyQuotaProbe(now.Add(time.Minute)); due {
			t.Fatalf("AgyQuotaProbe unexpectedly due before 20m Fails backoff")
		}
		if wait := c.HealthRoundDelay(now, DefaultHealthInterval); wait != HealthTick {
			t.Fatalf("HealthRoundDelay = %v, want HealthTick (%v) matching AgyQuotaProbe", wait, HealthTick)
		}
	})
}

func TestAGYQuotaProbeDefersPeriodicChecksUntilFutureLimitReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	checkedAt := now.Add(-35 * time.Minute) // past 30m steady-state cooldown
	distantReset := now.Add(72 * time.Hour)

	t.Run("distant limit_resets skips periodic probe until reset plus settle buffer", func(t *testing.T) {
		h := LauncherHealth{
			Machine:     "worker",
			Launcher:    "agy",
			Channel:     "native:agy",
			Agent:       "agy",
			State:       HealthFailing,
			Kind:        ErrKindUsageLimit,
			CheckedAt:   checkedAt,
			Fails:       10,
			ResetsAt:    &distantReset,
			LimitModels: []string{"model:claude-opus-4-6-thinking"},
			LimitResets: map[string]time.Time{"model:claude-opus-4-6-thinking": distantReset},
			ModelCooldowns: map[string]modelQuotaCooldown{
				"model:claude-opus-4-6-thinking": {Failures: 10, CheckedAt: checkedAt},
			},
		}

		// At +35m, +24h, and right before reset+LimitContinueAfter: must not be due, yet still names the model.
		for _, probeAt := range []time.Time{
			now,
			now.Add(24 * time.Hour),
			distantReset,
			distantReset.Add(LimitContinueAfter - time.Second),
		} {
			model, due := h.AgyQuotaProbe(probeAt)
			if due {
				t.Fatalf("AgyQuotaProbe(%v) unexpectedly due before reset+LimitContinueAfter (%v)", probeAt, distantReset.Add(LimitContinueAfter))
			}
			if model != "claude-opus-4-6-thinking" {
				t.Fatalf("AgyQuotaProbe(%v) model = %q, want claude-opus-4-6-thinking", probeAt, model)
			}
		}

		// Once reset + LimitContinueAfter arrives, periodic probe becomes due.
		model, due := h.AgyQuotaProbe(distantReset.Add(LimitContinueAfter))
		if !due || model != "claude-opus-4-6-thinking" {
			t.Fatalf("AgyQuotaProbe at reset+LimitContinueAfter = (%q, %v), want (claude-opus-4-6-thinking, true)", model, due)
		}

		// HealthRoundDelay stays at HealthTick while far away and wakes promptly near reset+LimitContinueAfter.
		host := newHealthCleanupHost(t)
		host.standalone = true
		c := New(host)
		c.health.Mu.Lock()
		c.health.Loaded = true
		c.health.Recs = map[string]*LauncherHealth{ChannelHealthKey("worker", "native:agy"): &h}
		c.health.Mu.Unlock()

		if wait := c.HealthRoundDelay(now, DefaultHealthInterval); wait != HealthTick {
			t.Fatalf("HealthRoundDelay(far) = %v, want HealthTick (%v)", wait, HealthTick)
		}
		near := distantReset.Add(LimitContinueAfter - 20*time.Second)
		if wait := c.HealthRoundDelay(near, DefaultHealthInterval); wait != 20*time.Second {
			t.Fatalf("HealthRoundDelay(near) = %v, want 20s", wait)
		}
	})

	t.Run("another model without reset or with expired reset is still probed on schedule", func(t *testing.T) {
		pastReset := now.Add(-10 * time.Minute)
		h := LauncherHealth{
			Machine:     "worker",
			Launcher:    "agy",
			Agent:       "agy",
			State:       HealthFailing,
			Kind:        ErrKindUsageLimit,
			CheckedAt:   checkedAt,
			LimitModels: []string{"model:claude-opus-4-6-thinking", "model:gemini-4-carbon"},
			LimitResets: map[string]time.Time{
				"model:claude-opus-4-6-thinking": distantReset,
				"model:gemini-4-carbon":          pastReset,
			},
			ModelCooldowns: map[string]modelQuotaCooldown{
				"model:claude-opus-4-6-thinking": {Failures: 10, CheckedAt: checkedAt},
				"model:gemini-4-carbon":          {Failures: 1, CheckedAt: checkedAt},
			},
		}
		model, due := h.AgyQuotaProbe(now)
		if !due || model != "gemini-4-carbon" {
			t.Fatalf("AgyQuotaProbe = (%q, %v), want (gemini-4-carbon, true)", model, due)
		}
	})

	t.Run("reset beyond HealthLimitMax falls back to bounded cooldown", func(t *testing.T) {
		bogusReset := now.Add(HealthLimitMax + 24*time.Hour)
		h := LauncherHealth{
			Machine:     "worker",
			Launcher:    "agy",
			Agent:       "agy",
			State:       HealthFailing,
			Kind:        ErrKindUsageLimit,
			CheckedAt:   checkedAt,
			LimitModels: []string{"model:claude-opus-4-6-thinking"},
			LimitResets: map[string]time.Time{"model:claude-opus-4-6-thinking": bogusReset},
			ModelCooldowns: map[string]modelQuotaCooldown{
				"model:claude-opus-4-6-thinking": {Failures: 4, CheckedAt: checkedAt},
			},
		}
		model, due := h.AgyQuotaProbe(now)
		if !due || model != "claude-opus-4-6-thinking" {
			t.Fatalf("AgyQuotaProbe with >HealthLimitMax reset = (%q, %v), want due", model, due)
		}
	})
}
