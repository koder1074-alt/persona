package scheduledrun

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func quietSupervisionItems(t *testing.T, mutate func([]proto.Item) []proto.Item) []proto.Item {
	t.Helper()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	items := []proto.Item{
		{
			ID: "prompt", Seq: 1, TS: now, Role: "user", Kind: proto.KindText,
			Text: "Check CI", Source: &proto.MessageSource{Kind: proto.SourcePatrol, Title: "CI"},
		},
		{
			ID: "finish-use", Seq: 2, TS: now.Add(time.Minute), Role: "assistant", Kind: proto.KindToolUse,
			ToolUseID: "finish", ToolName: "mcp__persona__supervision_finish",
			ToolInput: []byte(`{"visibility":"silent","summary":"All checks passed."}`),
		},
		{
			ID: "finish-result", Seq: 3, TS: now.Add(time.Minute + time.Second), Role: "user",
			Kind: proto.KindToolResult, ToolUseID: "finish",
			Text: `{"visibility":"silent","summary":"All checks passed.","level":"triage"}`,
		},
	}
	if mutate != nil {
		items = mutate(items)
	}
	return items
}

func TestQuietSilentSupervisionItemsAcceptsValidReceipt(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	items := quietSupervisionItems(t, nil)

	summary, ok := QuietSilentSupervisionItems(items, now, time.Minute, "CI", scheduledPromptForTest)
	if !ok || summary != "All checks passed." {
		t.Fatalf("QuietSilentSupervisionItems = %q, %v; want clean summary", summary, ok)
	}
}

func TestQuietSilentSupervisionItemsVetoMatrix(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		mutate func([]proto.Item) []proto.Item
	}{
		{
			name: "downgraded receipt",
			mutate: func(items []proto.Item) []proto.Item {
				items[2].Text = `{"visibility":"user","noop":true,"downgraded":true,"summary":"Seen."}`
				return items
			},
		},
		{
			name: "noop receipt",
			mutate: func(items []proto.Item) []proto.Item {
				items[2].Text = `{"visibility":"silent","noop":true,"summary":"Seen."}`
				return items
			},
		},
		{
			name: "tool result error",
			mutate: func(items []proto.Item) []proto.Item {
				items[2].IsError = true
				items[2].Text = `{"error":"failed"}`
				return items
			},
		},
		{
			name: "receipt is_error",
			mutate: func(items []proto.Item) []proto.Item {
				items[2].Text = `{"visibility":"silent","is_error":true,"summary":"Failed."}`
				return items
			},
		},
		{
			name: "mixed schedule quiet receipt",
			mutate: func(items []proto.Item) []proto.Item {
				extraUse := items[1]
				extraUse.ID, extraUse.ToolUseID = "quiet-use", "quiet"
				extraUse.ToolName = "mcp__persona__schedule_run_quiet"
				extraResult := items[2]
				extraResult.ID, extraResult.ToolUseID = "quiet-result", "quiet"
				extraResult.Text = `{"quiet":true,"summary":"All clear."}`
				items = append(items, extraUse, extraResult)
				return items
			},
		},
		{
			name: "notify user",
			mutate: func(items []proto.Item) []proto.Item {
				return append(items,
					proto.Item{ID: "notify-use", Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "notify", ToolName: "mcp__persona__notify_user"},
					proto.Item{ID: "notify-result", Role: "user", Kind: proto.KindToolResult, ToolUseID: "notify", Text: `{"ok":true}`},
				)
			},
		},
		{
			name: "ask user",
			mutate: func(items []proto.Item) []proto.Item {
				return append(items,
					proto.Item{ID: "ask-use", Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "ask", ToolName: "mcp__persona__ask_user"},
					proto.Item{ID: "ask-result", Role: "user", Kind: proto.KindToolResult, ToolUseID: "ask", Text: `{"ok":true}`},
				)
			},
		},
		{
			name: "inbox post",
			mutate: func(items []proto.Item) []proto.Item {
				return append(items,
					proto.Item{ID: "inbox-use", Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "inbox", ToolName: "mcp__persona__inbox_post"},
					proto.Item{ID: "inbox-result", Role: "user", Kind: proto.KindToolResult, ToolUseID: "inbox", Text: `{"ok":true}`},
				)
			},
		},
		{
			name: "human input after receipt",
			mutate: func(items []proto.Item) []proto.Item {
				return append(items, proto.Item{ID: "human", Role: "user", Kind: proto.KindText, Text: "and now?"})
			},
		},
		{
			name: "human image after receipt",
			mutate: func(items []proto.Item) []proto.Item {
				return append(items, proto.Item{ID: "image", Role: "user", Kind: proto.KindImage, Text: "screenshot"})
			},
		},
		{
			name: "unrecovered tool error",
			mutate: func(items []proto.Item) []proto.Item {
				items = append(items[:2],
					proto.Item{ID: "bash-use", Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "bash", ToolName: "Bash"},
					proto.Item{ID: "bash-error", Role: "user", Kind: proto.KindToolResult, ToolUseID: "bash", IsError: true, Text: "boom"},
				)
				return append(items, items[2:]...)
			},
		},
		{
			name: "new text after finish",
			mutate: func(items []proto.Item) []proto.Item {
				return append(items, proto.Item{ID: "later", Role: "user", Kind: proto.KindText, Text: "queued? no", Queued: false})
			},
		},
		{
			name: "summary too long",
			mutate: func(items []proto.Item) []proto.Item {
				long := strings.Repeat("x", 301)
				items[1].ToolInput = []byte(`{"visibility":"silent","summary":"` + long + `"}`)
				items[2].Text = `{"visibility":"silent","summary":"` + long + `"}`
				return items
			},
		},
		{
			name: "visible finish",
			mutate: func(items []proto.Item) []proto.Item {
				items[1].ToolInput = []byte(`{"visibility":"user","summary":"Needs you."}`)
				items[2].Text = `{"visibility":"user","summary":"Needs you."}`
				return items
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			items := quietSupervisionItems(t, tc.mutate)
			if summary, ok := QuietSilentSupervisionItems(items, now, time.Minute, "CI", scheduledPromptForTest); ok {
				t.Fatalf("accepted unsafe supervision turn: %q", summary)
			}
		})
	}
}

func scheduledPromptForTest(item proto.Item, label string) bool {
	src := prompts.ItemSource(item)
	return src != nil && (src.Kind == proto.SourcePatrol || src.Kind == proto.SourceFollowup) && src.Title == label
}
