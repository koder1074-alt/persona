package extmgr

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/settings/permissions"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

type previewConnector struct {
	name    string
	preview *proto.ApprovalMessagePreview
	applied atomic.Int32
}

func (*previewConnector) ID() string   { return "prevext" }
func (*previewConnector) Name() string { return "PreviewExt" }
func (*previewConnector) Manifest() connector.Manifest {
	return connector.Manifest{Capabilities: []connector.Capability{connector.CapStatus, connector.CapActions}}
}
func (*previewConnector) Status(context.Context) connector.Status {
	return connector.Status{State: connector.StateOK}
}
func (c *previewConnector) actionName() string {
	if c.name != "" {
		return c.name
	}
	return "prevext_send"
}
func (c *previewConnector) Actions() []proto.Tool {
	return []proto.Tool{{Name: c.actionName()}}
}
func (c *previewConnector) Describe(_ context.Context, name string, _ json.RawMessage) (connector.Action, string, error) {
	return connector.Action{Name: name, Preview: c.preview}, "Send preview", nil
}
func (c *previewConnector) Do(context.Context, string, json.RawMessage) (string, error) {
	c.applied.Add(1)
	return "sent", nil
}

func TestConnectorCardCarriesMessagePreviewAndReviewFloor(t *testing.T) {
	ctx := context.Background()
	h := newTestManager(t)
	h.startConnectorGate(ctx)
	c := &previewConnector{preview: &proto.ApprovalMessagePreview{
		Channel: "larkx_send", Operation: "send", TargetName: "Release chat", TargetID: "oc_release",
		Body: "hello", OriginalRunes: 5,
	}}
	if err := h.addConnector(c); err != nil {
		t.Fatal(err)
	}
	var got proto.Interaction
	yes := true
	hubOf(h).answer = func(ix proto.Interaction) proto.Resolution {
		got = ix
		return proto.Resolution{Allow: &yes}
	}
	ownerCtx := connector.WithOwnerCaller(ctx)
	if res := h.callConnector(ownerCtx, asker{machine: "box", session: "conv-preview"}, "prevext_send", json.RawMessage(`{"text":"hello"}`)); res.IsError {
		t.Fatalf("callConnector failed: %+v", res)
	}
	if got.MessagePreview == nil || got.MessagePreview.Body != "hello" || got.MessagePreview.TargetName != "Release chat" {
		t.Fatalf("card preview = %+v", got.MessagePreview)
	}
	if got.RequiresReview {
		t.Fatal("full preview without editable text must not require review")
	}

	c.preview = nil
	if res := h.callConnector(ownerCtx, asker{machine: "box", session: "conv-preview"}, "prevext_send", json.RawMessage(`{"text":"hello"}`)); res.IsError {
		t.Fatalf("callConnector without preview failed: %+v", res)
	}
	if !got.RequiresReview {
		t.Fatal("outward card with absent preview and no editable text must require review")
	}
}

func TestAutonomousLarkxEditLongOriginalWaitsForOwnerCard(t *testing.T) {
	h := newTestManager(t)
	h.startConnectorGate(context.Background())
	longOriginal := strings.Repeat("o", 400)
	c := &previewConnector{
		name: "prevext_larkx_edit",
		preview: &proto.ApprovalMessagePreview{
			Channel: "larkx_edit", Operation: "edit", Body: "Updated long message",
			Truncated: true, TruncationReason: proto.MessagePreviewTruncationCard, OriginalRunes: len([]rune(longOriginal)),
		},
	}
	if err := h.addConnector(c); err != nil {
		t.Fatal(err)
	}
	caller := autonomy.EvaluateCallerTrust(autonomy.NewCallerContext(
		permissions.OrchestrationAutonomous, "box", "conv-edit").WithRoles(true, false, false, false))
	settings := newMemSettingsStore()
	var captured proto.Interaction
	var operation approval.Operation
	h.opts.AskPrepared = func(ctx context.Context, ix proto.Interaction, op approval.Operation) (approval.Outcome, error) {
		if !ix.RequiresReview || ix.MessagePreview == nil || !ix.MessagePreview.Truncated {
			t.Fatalf("long original did not require full review: %+v", ix)
		}
		out, handled, err := autonomy.TryPreparedCard(ctx, autonomy.NewEngine(), settings, caller, &ix, op,
			func() bool { return false }, nil, autonomy.CaptureHooks{})
		if handled || err != nil {
			t.Fatalf("review-required edit was selected cardlessly: handled=%v out=%+v err=%v", handled, out, err)
		}
		captured, operation = ix, op
		return approval.Outcome{Clarifying: true, Text: approval.WaitingText}, nil
	}
	res := h.callConnector(connector.WithOwnerCaller(context.Background()), asker{machine: "box", session: "conv-edit"},
		"prevext_larkx_edit", json.RawMessage(`{"chat":"chat","message_id":"message","text":"Updated long message"}`))
	if res.IsError || len(res.Content) == 0 || res.Content[0].Text != approval.WaitingText {
		t.Fatalf("callConnector = %+v, want a retained owner card", res)
	}
	if c.applied.Load() != 0 {
		t.Fatalf("edit executed before owner confirmation: %d", c.applied.Load())
	}
	if !operation.OwnerOnly || captured.ToolName != "prevext_larkx_edit" {
		t.Fatalf("operation/card not reserved for owner: ownerOnly=%v tool=%q", operation.OwnerOnly, captured.ToolName)
	}
	yes := true
	text, err := operation.Apply(context.Background(), proto.Resolution{Allow: &yes})
	if err != nil || text != "sent" || c.applied.Load() != 1 {
		t.Fatalf("owner Apply = %q, %v; calls=%d", text, err, c.applied.Load())
	}
}

func TestConnectorReviewRequiredPreviewStaysOwnerOnlyForAutonomousGate(t *testing.T) {
	cases := []struct {
		name        string
		preview     *proto.ApprovalMessagePreview
		confirmEach bool
		ownerOnly   bool
	}{
		{
			name: "truncated original or quoted edit context",
			preview: &proto.ApprovalMessagePreview{
				Channel: "larkx_edit", Operation: "edit", Body: "Updated text",
				Truncated: true, TruncationReason: proto.MessagePreviewTruncationCard,
			},
			ownerOnly: true,
		},
		{
			name:      "missing canonical preview",
			ownerOnly: true,
		},
		{
			name: "blank preview body",
			preview: &proto.ApprovalMessagePreview{
				Channel: "larkx_edit", Operation: "edit", Body: "  ",
			},
			ownerOnly: true,
		},
		{
			name: "everyone mention",
			preview: &proto.ApprovalMessagePreview{
				Channel: "larkx_edit", Operation: "edit", Body: "Updated text", Mentions: []string{"All"},
			},
			ownerOnly: true,
		},
		{
			name: "complete edit preview keeps existing policy",
			preview: &proto.ApprovalMessagePreview{
				Channel: "larkx_edit", Operation: "edit", Body: "Updated text",
			},
		},
		{
			name: "confirm each conversation",
			preview: &proto.ApprovalMessagePreview{
				Channel: "larkx_edit", Operation: "edit", Body: "Updated text",
			},
			confirmEach: true,
			ownerOnly:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestManager(t)
			h.startConnectorGate(context.Background())
			c := &previewConnector{preview: tc.preview}
			if err := h.addConnector(c); err != nil {
				t.Fatal(err)
			}
			var got approval.Operation
			h.opts.AskPrepared = func(_ context.Context, _ proto.Interaction, op approval.Operation) (approval.Outcome, error) {
				got = op
				return approval.Outcome{Clarifying: true, Text: approval.WaitingText}, nil
			}
			callCtx := connector.WithOwnerCaller(context.Background())
			if tc.confirmEach {
				callCtx = connector.ConfirmEach(callCtx)
			}
			res := h.callConnector(callCtx, asker{machine: "box", session: "conv-preview"},
				"prevext_send", json.RawMessage(`{"chat":"chat","message_id":"message","text":"Updated text"}`))
			if res.IsError {
				t.Fatalf("callConnector failed: %+v", res)
			}
			if got.Apply == nil {
				t.Fatal("AskPrepared was not called with an apply operation")
			}
			if got.OwnerOnly != tc.ownerOnly {
				t.Fatalf("OwnerOnly = %v, want %v", got.OwnerOnly, tc.ownerOnly)
			}
			yes := true
			if tc.ownerOnly {
				_, err := got.Apply(context.Background(), proto.Resolution{
					Allow: &yes, AnsweredBy: proto.AnsweredByAssistant, Reason: "autonomous",
				})
				if !errors.Is(err, approval.ErrNotApplied) {
					t.Fatalf("autonomous Apply error = %v, want ErrNotApplied", err)
				}
			}
			text, err := got.Apply(context.Background(), proto.Resolution{Allow: &yes})
			if err != nil || text != "sent" {
				t.Fatalf("owner-confirmed Apply = %q, %v; want the connector result", text, err)
			}
		})
	}
}
