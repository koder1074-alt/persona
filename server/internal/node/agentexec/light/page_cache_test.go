package light

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

func TestDiskItemsPageMoreAfterExactSeqBoundary(t *testing.T) {
	t.Parallel()

	// 499 single-item lines plus one final line (Seq=500) carrying 4 items -> 503 total items.
	// Expanding k past the equal-Seq boundary consumes every remaining item, so more_after must be false.
	items := make([]proto.Item, 0, 503)
	for seq := 1; seq <= 499; seq++ {
		items = append(items, proto.Item{ID: "id", Seq: seq, Text: "x"})
	}
	for k := 0; k < 4; k++ {
		items = append(items, proto.Item{ID: "tail", Seq: 500, Text: "tail"})
	}

	raw, _ := json.Marshal(map[string]any{"after_seq": 0})
	page := DiskItemsPage(items, 500, "h", raw)
	gotItems := page["items"].([]proto.Item)
	if len(gotItems) != 503 {
		t.Fatalf("len(items) = %d, want 503", len(gotItems))
	}
	if page["more_after"] != false {
		t.Fatalf("more_after = %v, want false when equal-Seq expansion reaches the end", page["more_after"])
	}

	// Adding one more item on a higher Seq must report more_after=true.
	items = append(items, proto.Item{ID: "next", Seq: 501, Text: "next"})
	page2 := DiskItemsPage(items, 501, "h", raw)
	if page2["more_after"] != true {
		t.Fatalf("more_after = %v, want true when items remain after equal-Seq boundary", page2["more_after"])
	}
	if len(page2["items"].([]proto.Item)) != 503 {
		t.Fatalf("len(items) = %d, want 503 before Seq 501", len(page2["items"].([]proto.Item)))
	}
}

func TestNumericSecondsRejectsInt64Overflow(t *testing.T) {
	t.Parallel()

	fallback := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, raw := range []string{
		`"18446744073709551617"`, // wraps to 1 under unchecked int64 multiply-add
		`"99999999999999999999"`,
		`"9223372036854775808"`, // MaxInt64 + 1
	} {
		got := timestamp(json.RawMessage(raw), fallback)
		if !got.Equal(fallback) {
			t.Fatalf("timestamp(%s) = %v, want fallback %v", raw, got, fallback)
		}
	}
	// Valid epoch seconds and epoch milliseconds strings still parse.
	if got := timestamp(json.RawMessage(`"1700000000"`), fallback); !got.Equal(time.Unix(1700000000, 0).UTC()) {
		t.Fatalf("timestamp seconds = %v", got)
	}
	if got := timestamp(json.RawMessage(`"1700000000123"`), fallback); !got.Equal(time.UnixMilli(1700000000123).UTC()) {
		t.Fatalf("timestamp millis = %v", got)
	}
}

func TestDiskStoreAndFullIndexBackwardClockAndGlobDir(t *testing.T) {
	t.Parallel()

	// Directory containing glob metacharacters ('[', ']') must still discover sessions.
	base := filepath.Join(t.TempDir(), "agent[work]", "sessions")
	sub := filepath.Join(base, "-proj-a")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	firstFile := filepath.Join(sub, "2026-06-01_11111111-1111-7111-8111-111111111111.jsonl")
	if err := os.WriteFile(firstFile, []byte(`{"type":"session","id":"11111111-1111-7111-8111-111111111111","cwd":"/repo","title":"first"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	disk := NewDiskStore()
	disk.Now = func() time.Time { return now }
	full := NewFullIndex()
	full.Now = func() time.Time { return now }

	if got := disk.Sessions(base); len(got) != 1 || got[0].Title != "first" {
		t.Fatalf("DiskStore.Sessions(glob dir) = %+v, want 1 session", got)
	}
	if got := full.Sessions(base); len(got) != 1 || got[0].Title != "first" {
		t.Fatalf("FullIndex.Sessions(glob dir) = %+v, want 1 session", got)
	}

	// Add a second session and step the wall clock backward; both caches must refresh instead of stalling.
	secondFile := filepath.Join(sub, "2026-06-01_22222222-2222-7222-8222-222222222222.jsonl")
	if err := os.WriteFile(secondFile, []byte(`{"type":"session","id":"22222222-2222-7222-8222-222222222222","cwd":"/repo","title":"second"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(-5 * time.Minute)

	if got := disk.Sessions(base); len(got) != 2 {
		t.Fatalf("DiskStore.Sessions after backward clock step = %d sessions, want 2", len(got))
	}
	if got := full.Sessions(base); len(got) != 2 {
		t.Fatalf("FullIndex.Sessions after backward clock step = %d sessions, want 2", len(got))
	}
}

func TestRapidDiskItemsPageForwardInvariants(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(495, 520).Draw(rt, "n")
		items := make([]proto.Item, 0, n)
		seq := 1
		for i := 0; i < n; i++ {
			if i > 0 && rapid.Bool().Draw(rt, "advance") {
				seq++
			}
			items = append(items, proto.Item{ID: "i", Seq: seq})
		}
		raw, _ := json.Marshal(map[string]any{"after_seq": 0})
		page := DiskItemsPage(items, seq, "h", raw)
		got := page["items"].([]proto.Item)
		moreAfter := page["more_after"].(bool)
		if moreAfter != (len(got) < len(items)) {
			rt.Fatalf("more_after=%v disagrees with len(got)=%d < len(items)=%d", moreAfter, len(got), len(items))
		}
		if len(got) > 0 && len(got) < len(items) && got[len(got)-1].Seq == items[len(got)].Seq {
			rt.Fatalf("page split equal Seq=%d across boundary", got[len(got)-1].Seq)
		}
	})
}
