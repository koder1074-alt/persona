package agy

import (
	"testing"

	agytranscript "github.com/nwverse/persona/server/internal/node/agentexec/agy/transcript"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestPaneHistoryPageTurnOriginSurvivesCompactionAndLongTail(t *testing.T) {
	items := []proto.Item{
		{ID: "old-owner", Seq: 1, Role: "user", Kind: proto.KindText, Text: "old synthetic request", ClientMsgID: "old-client"},
		{ID: "old-answer", Seq: 2, Role: "assistant", Kind: proto.KindText, Text: "old answer"},
		{ID: "compact", Seq: 3, Role: "system", Kind: proto.KindNotice, Text: "compacted"},
		{ID: "current-owner", Seq: 4, Role: "user", Kind: proto.KindText, Text: "current synthetic request", ClientMsgID: "current-client"},
		{ID: "tool", Seq: 5, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "tool-synthetic", Text: "work"},
	}
	h := *agytranscript.NewAgyHistory().SetToken("synthetic-history").SetSeq(5).SetItems(items)
	deps := PaneFSMDeps{
		AttachUses:     func(string, []proto.Item, bool, map[string]proto.Item) bool { return true },
		AttachUsesLazy: func(string, []proto.Item, bool, func() map[string]proto.Item) bool { return true },
	}
	page := PaneHistoryPage(deps, h, nil, PanePageParams{Turns: 1}, "runtime-synthetic")
	if page.TurnOrigin == nil || !page.TurnOrigin.Complete || page.TurnOrigin.Opening == nil {
		t.Fatalf("turn origin = %+v", page.TurnOrigin)
	}
	if page.TurnOrigin.Opening.ID != "current-owner" || len(page.TurnOrigin.UserItems) != 1 ||
		page.TurnOrigin.UserItems[0].ID != "current-owner" {
		t.Fatalf("origin = %+v, want only the current owner input", page.TurnOrigin)
	}

	older := PaneHistoryPage(deps, h, nil, PanePageParams{Turns: 1, BeforeSeq: 4}, "runtime-synthetic")
	if older.TurnOrigin != nil {
		t.Fatalf("older page returned turn origin: %+v", older.TurnOrigin)
	}
}
