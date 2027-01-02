package models

import (
	"context"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/proto"
)

type applyBindingHost struct {
	*healthCleanupHost
	launcherRecovery map[string]assistantwire.LauncherRecovery
}

func (h *applyBindingHost) Hello(ctx context.Context) assistantwire.Hello {
	v := h.healthCleanupHost.Hello(ctx)
	if h.launcherRecovery != nil {
		v.Models.LauncherRecovery = h.launcherRecovery
	}
	return v
}

func newApplyBindingHost(t *testing.T) *applyBindingHost {
	t.Helper()
	return &applyBindingHost{healthCleanupHost: newHealthCleanupHost(t)}
}

func (h *applyBindingHost) Settings(context.Context) SettingsView {
	return SettingsView{launcher: "agy"}
}

func (h *applyBindingHost) AdmissionLauncherGroups(context.Context) ([]LauncherGroup, bool) {
	return nil, false
}

func TestApplyModelBindingInheritsModelWithExplicitEffort(t *testing.T) {
	for _, tc := range []struct {
		name, machine, launcher, model, effort, wantModel, wantEffort string
		catalog                                                       bool
	}{
		{"cold agy variant", "server", "agy", "gemini-test-neon-xhigh", "low", "gemini-test-neon-low", "", false},
		{"cold agy variant without machine_id", "", "agy", "gemini-test-neon-xhigh", "low", "gemini-test-neon-low", "", false},
		{"catalog agy variant", "server", "agy", "gemini-test-neon-xhigh", "low", "gemini-test-neon-low", "", true},
		{"ordinary claude model", "server", "claude", "claude-test-opus", "low", "claude-test-opus", "low", false},
		{"non-agy suffix stays literal", "server", "claude", "gemini-test-neon-xhigh", "low", "gemini-test-neon-xhigh", "low", false},
		{"agy non-variant", "server", "agy", "gemini-test-pro", "low", "gemini-test-pro", "low", false},
		{"catalog lone suffix", "server", "agy", "solo-max", "low", "solo-max", "low", true},
		{"catalog missing effort variant", "server", "agy", "gemini-test-neon-xhigh", "ultra", "gemini-test-neon-xhigh", "ultra", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(newApplyBindingHost(t))
			ctx := t.Context()
			if tc.catalog {
				seedAgyVariantCatalog(t, c, tc.machine, tc.launcher)
			}
			if err := c.SaveModelRecord(ctx, "assistant", 0, assistantwire.ModelBinding{
				Provider: LauncherProvider(tc.launcher), Model: tc.model, Effort: "xhigh",
			}); err != nil {
				t.Fatal(err)
			}
			params := map[string]any{"launcher": tc.launcher, "effort": tc.effort}
			if tc.machine != "" {
				params["machine_id"] = tc.machine
			}
			if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
				t.Fatal(err)
			}
			if params["launcher"] != tc.launcher || params["model"] != tc.wantModel {
				t.Fatalf("inherited launcher/model = %v, want %s/%s", params, tc.launcher, tc.wantModel)
			}
			effort, present := params["effort"]
			if tc.wantEffort == "" {
				if present {
					t.Fatalf("folded effort must be omitted, got %v", effort)
				}
			} else if !present || effort != tc.wantEffort {
				t.Fatalf("explicit effort = %v (present=%v), want %q", effort, present, tc.wantEffort)
			}
		})
	}
}

func TestApplyModelBindingDoesNotInheritGlobalEffortOnModelOverride(t *testing.T) {
	ctx := t.Context()

	newComponent := func(t *testing.T, purpose string, binding assistantwire.ModelBinding) *Component {
		t.Helper()
		h := newApplyBindingHost(t)
		c := New(h)
		if err := c.SaveModelRecord(ctx, purpose, 0, binding); err != nil {
			t.Fatalf("SaveModelRecord(%s): %v", purpose, err)
		}
		return c
	}

	t.Run("same launcher explicit different model omits global default effort", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "gemini-4-neon-xhigh",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"launcher": "agy",
			"model":    "gemini-4-neon-low",
			"effort":   "",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != "gemini-4-neon-low" {
			t.Fatalf("unexpected launcher/model: %v", params)
		}
		if effort, exists := params["effort"]; exists {
			t.Fatalf("global default effort leaked onto overridden model: effort=%v params=%v", effort, params)
		}
	})

	t.Run("explicit model override without launcher omits global default effort", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "gemini-4-neon-xhigh",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"model": "gemini-4-neon-low",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != "gemini-4-neon-low" {
			t.Fatalf("unexpected launcher/model: %v", params)
		}
		if effort, exists := params["effort"]; exists {
			t.Fatalf("global default effort leaked when launcher omitted: effort=%v params=%v", effort, params)
		}
	})

	t.Run("explicit model override when global default model is empty omits global default effort", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"launcher": "agy",
			"model":    "gemini-4-neon-low",
			"effort":   "",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != "gemini-4-neon-low" {
			t.Fatalf("unexpected launcher/model: %v", params)
		}
		if effort, exists := params["effort"]; exists {
			t.Fatalf("global default effort leaked onto explicit model when default model empty: effort=%v params=%v", effort, params)
		}
	})

	t.Run("same launcher without model override keeps global default effort", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "gemini-4-neon-xhigh",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"launcher": "agy",
			"effort":   "",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != "gemini-4-neon-xhigh" || params["effort"] != "xhigh" {
			t.Fatalf("same-launcher default inheritance broke: %v", params)
		}
	})

	t.Run("same launcher and same model as global default keeps global default effort", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "gemini-4-neon-xhigh",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"launcher": "agy",
			"model":    "gemini-4-neon-xhigh",
			"effort":   "",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != "gemini-4-neon-xhigh" || params["effort"] != "xhigh" {
			t.Fatalf("same-model default effort inheritance broke: %v", params)
		}
	})

	t.Run("explicit effort wins on overridden model", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "gemini-4-neon-xhigh",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"launcher": "agy",
			"model":    "gemini-4-neon-low",
			"effort":   "low",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, false); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != "gemini-4-neon-low" || params["effort"] != "low" {
			t.Fatalf("explicit effort lost: %v", params)
		}
	})

	t.Run("launcherDefaultModel clears model without breaking explicit effort", func(t *testing.T) {
		c := newComponent(t, "assistant", assistantwire.ModelBinding{
			Provider: "launcher.agy",
			Model:    "gemini-4-neon-xhigh",
			Effort:   "xhigh",
		})
		params := map[string]any{
			"launcher": "agy",
			"effort":   "medium",
		}
		if err := c.ApplyModelBinding(ctx, "assistant", params, true); err != nil {
			t.Fatalf("ApplyModelBinding: %v", err)
		}
		if params["launcher"] != "agy" || params["model"] != nil || params["effort"] != "medium" {
			t.Fatalf("launcherDefaultModel semantics changed: %v", params)
		}
	})
}

func TestApplyModelMeetingRoomDefaultsLowEffortWhenInherited(t *testing.T) {
	ctx := t.Context()
	c := New(newApplyBindingHost(t))
	if err := c.SaveModelRecord(ctx, "assistant", 0, assistantwire.ModelBinding{
		Provider: "launcher.claude",
		Model:    "main-model",
		Effort:   "high",
	}); err != nil {
		t.Fatal(err)
	}

	// Inherited meeting.room keeps assistant's launcher & model, defaults effort to "low", and exposes
	// that default in both ResolveModel and the Model settings catalog view.
	resolved, err := c.ResolveModel(ctx, kb.PurposeMeetingRoom)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Effort != "low" {
		t.Fatalf("ResolveModel(meeting.room).Effort = %q, want low", resolved.Effort)
	}
	if p, err := c.ModelPurpose(ctx, kb.PurposeMeetingRoom, nil); err != nil {
		t.Fatal(err)
	} else if p.Effective.Effort != "low" || p.EffectiveResolved == nil || p.EffectiveResolved.Effort != "low" {
		t.Fatalf("Model settings meeting.room effective=%+v resolved=%+v, want effort=low", p.Effective, p.EffectiveResolved)
	}

	roomParams := map[string]any{}
	if err := c.ApplyModel(ctx, kb.PurposeMeetingRoom, roomParams); err != nil {
		t.Fatal(err)
	}
	if roomParams["launcher"] != "claude" || roomParams["model"] != "main-model" || roomParams["effort"] != "low" {
		t.Fatalf("inherited meeting.room = %v, want launcher=claude model=main-model effort=low", roomParams)
	}

	// A model that takes no effort (for example claude-haiku-4-5) keeps effort empty rather than forcing "low".
	if err := c.SaveModelRecord(ctx, "assistant", 1, assistantwire.ModelBinding{
		Provider: "launcher.claude",
		Model:    "claude-haiku-4-5",
	}); err != nil {
		t.Fatal(err)
	}
	noEffortParams := map[string]any{}
	if err := c.ApplyModel(ctx, kb.PurposeMeetingRoom, noEffortParams); err != nil {
		t.Fatal(err)
	}
	if noEffortParams["effort"] != nil && noEffortParams["effort"] != "" {
		t.Fatalf("NoEffort model meeting.room effort = %v, want empty", noEffortParams["effort"])
	}
	if p, err := c.ModelPurpose(ctx, kb.PurposeMeetingRoom, nil); err != nil {
		t.Fatal(err)
	} else if p.Effective.Effort != "" || (p.EffectiveResolved != nil && p.EffectiveResolved.Effort != "") {
		t.Fatalf("NoEffort model settings meeting.room effective=%+v resolved=%+v, want empty effort", p.Effective, p.EffectiveResolved)
	}

	// Restore main-model on assistant before checking main assistant effort & explicit override.
	if err := c.SaveModelRecord(ctx, "assistant", 2, assistantwire.ModelBinding{
		Provider: "launcher.claude",
		Model:    "main-model",
		Effort:   "high",
	}); err != nil {
		t.Fatal(err)
	}

	// Main assistant still uses "high".
	mainParams := map[string]any{}
	if err := c.ApplyModel(ctx, "assistant", mainParams); err != nil {
		t.Fatal(err)
	}
	if mainParams["effort"] != "high" {
		t.Fatalf("assistant effort = %v, want high", mainParams["effort"])
	}

	// Explicit meeting.room effort override is respected.
	if err := c.SaveModelRecord(ctx, kb.PurposeMeetingRoom, 0, assistantwire.ModelBinding{
		Provider: "launcher.claude",
		Model:    "room-model",
		Effort:   "medium",
	}); err != nil {
		t.Fatal(err)
	}
	explicitParams := map[string]any{}
	if err := c.ApplyModel(ctx, kb.PurposeMeetingRoom, explicitParams); err != nil {
		t.Fatal(err)
	}
	if explicitParams["model"] != "room-model" || explicitParams["effort"] != "medium" {
		t.Fatalf("explicit meeting.room = %v, want model=room-model effort=medium", explicitParams)
	}
}

func withPickerLaunchers(t *testing.T, launchers ...proto.Launcher) *applyBindingHost {
	t.Helper()
	h := newApplyBindingHost(t)
	h.SetDevices(assistantwire.Device{ID: "box", Online: true, Reachable: true, ClaudeVersion: "2.1.0"})
	h.HandleCalls(func(_ context.Context, target, method string, _ any) (any, error) {
		if target == "box" && method == assistantwire.DeviceLaunchersList {
			return map[string]any{"launchers": launchers}, nil
		}
		return nil, assistantwire.ErrNoDevice
	})
	return h
}

func TestHonorsPreassignedSessionID(t *testing.T) {
	ctx := t.Context()
	nativeClaude := proto.Launcher{Name: "claude", Agent: "claude", Source: "builtin"}
	runtimeClaude := proto.Launcher{Name: "claude-rt", Agent: "claude", Source: "agentsdk"}
	codex := proto.Launcher{Name: "codex", Agent: "codex", Source: "path"}

	t.Run("explicit codex launcher never preassigns", func(t *testing.T) {
		c := New(withPickerLaunchers(t, nativeClaude, codex))
		if c.HonorsPreassignedSessionID(ctx, "box", "codex", true) {
			t.Fatal("codex does not honor new_session_id for ordinary conversation_new starts")
		}
	})
	t.Run("explicit required native claude launcher preassigns", func(t *testing.T) {
		c := New(withPickerLaunchers(t, nativeClaude))
		if !c.HonorsPreassignedSessionID(ctx, "box", "claude", true) {
			t.Fatal("required native claude launcher should honor new_session_id")
		}
	})
	t.Run("runtime-backed claude launcher never preassigns", func(t *testing.T) {
		c := New(withPickerLaunchers(t, runtimeClaude))
		if c.HonorsPreassignedSessionID(ctx, "box", "claude-rt", true) {
			t.Fatal("runtime-backed claude launcher ignores new_session_id for ordinary owner starts")
		}
		if err := c.SaveModelRecord(ctx, "assistant", 0, assistantwire.ModelBinding{Provider: "launcher.claude-rt"}); err != nil {
			t.Fatalf("SaveModelRecord: %v", err)
		}
		if c.HonorsPreassignedSessionID(ctx, "box", "", false) {
			t.Fatal("assistant binding to runtime-backed claude launcher must not preassign")
		}
	})
	t.Run("runtime-backed launcher named claude never preassigns", func(t *testing.T) {
		c := New(withPickerLaunchers(t, proto.Launcher{Name: "claude", Agent: "claude", Source: "agentsdk"}))
		if c.HonorsPreassignedSessionID(ctx, "box", "claude", true) {
			t.Fatal("runtime-backed launcher named claude must not preassign")
		}
	})
	t.Run("unavailable picker inventory fails closed", func(t *testing.T) {
		c := New(newApplyBindingHost(t))
		if c.HonorsPreassignedSessionID(ctx, "box", "claude", true) {
			t.Fatal("unknown launcher inventory must fail closed instead of assuming native claude")
		}
	})
	t.Run("assistant binding to codex never preassigns", func(t *testing.T) {
		c := New(withPickerLaunchers(t, nativeClaude, codex))
		if err := c.SaveModelRecord(ctx, "assistant", 0, assistantwire.ModelBinding{Provider: "launcher.codex"}); err != nil {
			t.Fatalf("SaveModelRecord: %v", err)
		}
		if c.HonorsPreassignedSessionID(ctx, "box", "", false) {
			t.Fatal("codex assistant binding must not preassign")
		}
	})
	t.Run("assistant binding to native claude without non-claude fallback preassigns", func(t *testing.T) {
		c := New(withPickerLaunchers(t, nativeClaude))
		if err := c.SaveModelRecord(ctx, "assistant", 0, assistantwire.ModelBinding{Provider: "launcher.claude"}); err != nil {
			t.Fatalf("SaveModelRecord: %v", err)
		}
		if !c.HonorsPreassignedSessionID(ctx, "box", "", false) {
			t.Fatal("native claude assistant binding without fallback should preassign")
		}
	})
	t.Run("native claude with codex or runtime recovery fallback never preassigns", func(t *testing.T) {
		for _, fb := range []string{"codex", "claude-rt"} {
			h := withPickerLaunchers(t, nativeClaude, runtimeClaude, codex)
			h.launcherRecovery = map[string]assistantwire.LauncherRecovery{
				"box": {Fallbacks: map[string][]string{"claude": {fb}}},
			}
			c := New(h)
			if c.HonorsPreassignedSessionID(ctx, "box", "claude", false) {
				t.Fatalf("claude start with %s fallback must not preassign", fb)
			}
			if !c.HonorsPreassignedSessionID(ctx, "box", "claude", true) {
				t.Fatalf("required native claude launcher skips %s fallback and should preassign", fb)
			}
		}
	})
	t.Run("unknown empty default does not preassign", func(t *testing.T) {
		c := New(withPickerLaunchers(t, nativeClaude))
		if c.HonorsPreassignedSessionID(ctx, "box", "", false) {
			t.Fatal("empty default without known claude engine must fail closed to baseline correlation")
		}
	})
}
