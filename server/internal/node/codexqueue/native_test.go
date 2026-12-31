package codexqueue_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/codexqueue"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

func TestDecodePayload(t *testing.T) {
	text, cid, ok := codexqueue.DecodePayload(`{"UserInput":{"client_id":"  cid-1  ","content":[{"type":"text","text":"hello"},{"type":"localImage","path":"/tmp/a.png"}]}}`)
	if !ok || cid != "cid-1" || text != "hello\n\n<attached_images>\n/tmp/a.png\n</attached_images>" {
		t.Fatalf("DecodePayload = (%q, %q, %v)", text, cid, ok)
	}
	_, cid2, ok := codexqueue.DecodePayload(`{"clientUserMessageId":"cid-camel","UserInput":{"content":[{"type":"text","text":"hi"}]}}`)
	if !ok || cid2 != "cid-camel" {
		t.Fatalf("camel fallback = (%q, %v)", cid2, ok)
	}
	if _, _, ok := codexqueue.DecodePayload(`{"Other":{}}`); ok {
		t.Fatal("non-UserInput payload must return ok=false")
	}
}

func TestNativeCacheByFileStamp(t *testing.T) {
	var cache codexqueue.NativeCache
	home := t.TempDir()
	db := filepath.Join(home, "queue_1.sqlite")
	if err := os.WriteFile(db, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	stamp := "v1"
	payload := `[{"thread_id":"t1","payload_json":"{\"UserInput\":{\"client_id\":\"c1\",\"content\":[{\"type\":\"text\",\"text\":\"first\"}]}}"}]`
	query := func(_ context.Context, _, _ string, into any) error {
		calls.Add(1)
		return json.Unmarshal([]byte(payload), into)
	}

	texts, cids, hasDB, err := cache.Read(home, time.Second, func(string) string { return stamp }, query)
	if err != nil || !hasDB || !reflect.DeepEqual(texts["t1"], []string{"first"}) || !reflect.DeepEqual(cids["t1"], []string{"c1"}) {
		t.Fatalf("first read = %v %v %v %v", texts, cids, hasDB, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// Mutating returned slice does not pollute the cache, and unchanged stamp hits cache.
	texts["t1"][0] = "mutated"
	texts2, _, _, err := cache.Read(home, time.Second, func(string) string { return stamp }, query)
	if err != nil || !reflect.DeepEqual(texts2["t1"], []string{"first"}) || calls.Load() != 1 {
		t.Fatalf("cached read = %v, err=%v, calls=%d", texts2, err, calls.Load())
	}

	// Stamp change invalidates cache and refreshes.
	stamp = "v2"
	payload = `[{"thread_id":"t1","payload_json":"{\"UserInput\":{\"client_id\":\"c1\",\"content\":[{\"type\":\"text\",\"text\":\"first\"}]}}"},{"thread_id":"t1","payload_json":"{\"UserInput\":{\"client_id\":\"c2\",\"content\":[{\"type\":\"text\",\"text\":\"second\"}]}}"}]`
	texts3, cids3, _, err := cache.Read(home, time.Second, func(string) string { return stamp }, query)
	if err != nil || !reflect.DeepEqual(texts3["t1"], []string{"first", "second"}) || !reflect.DeepEqual(cids3["t1"], []string{"c1", "c2"}) || calls.Load() != 2 {
		t.Fatalf("refreshed read = %v %v err=%v calls=%d", texts3, cids3, err, calls.Load())
	}

	// Removing DB clears cache without querying.
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	texts4, _, hasDB4, err := cache.Read(home, time.Second, func(string) string { return stamp }, query)
	if err != nil || hasDB4 || len(texts4) != 0 || calls.Load() != 2 {
		t.Fatalf("removed db = %v hasDB=%v err=%v calls=%d", texts4, hasDB4, err, calls.Load())
	}
}

func TestPickLatestCodexQueueDB(t *testing.T) {
	home := filepath.Join("/tmp", "codex-home")
	got := codexqueue.PickLatestCodexQueueDB(home, []string{
		"queue_2.sqlite",
		"queue_10.sqlite",
		"queue_10.sqlite-wal",
		"queue_bad.sqlite",
		"state_99.sqlite",
	})
	want := filepath.Join(home, "queue_10.sqlite")
	if got != want {
		t.Fatalf("PickLatestCodexQueueDB = %q, want %q", got, want)
	}
	if empty := codexqueue.PickLatestCodexQueueDB(home, []string{"state_5.sqlite"}); empty != "" {
		t.Fatalf("PickLatestCodexQueueDB without queue db = %q, want empty", empty)
	}
}

func TestLatestDBWithGlobMetacharacters(t *testing.T) {
	base := t.TempDir()
	sibling := filepath.Join(base, "a1")
	bracketed := filepath.Join(base, "a[1]")
	for _, dir := range []string{sibling, bracketed} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sibling, "queue_9.sqlite"), []byte("sibling"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codexqueue.LatestDB(bracketed); got != "" {
		t.Fatalf("LatestDB(%q) without local db = %q, want empty", bracketed, got)
	}
	want := filepath.Join(bracketed, "queue_2.sqlite")
	if err := os.WriteFile(want, []byte("local"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := codexqueue.LatestDB(bracketed); got != want {
		t.Fatalf("LatestDB(%q) = %q, want %q", bracketed, got, want)
	}
}

func TestLatestDBEmptyHomeKeepsWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "queue_3.sqlite"), []byte("cwd"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if got := codexqueue.LatestDB(""); got != "queue_3.sqlite" {
		t.Fatalf("LatestDB(\"\") = %q, want %q", got, "queue_3.sqlite")
	}
}

func TestNativeCacheColdStartEmptyStampAndDBSwitch(t *testing.T) {
	var cache codexqueue.NativeCache
	home := t.TempDir()
	db1 := filepath.Join(home, "queue_1.sqlite")
	db2 := filepath.Join(home, "queue_2.sqlite")

	var calls atomic.Int32
	payload := `[{"thread_id":"t1","payload_json":"{\"UserInput\":{\"client_id\":\"c1\",\"content\":[{\"type\":\"text\",\"text\":\"queued\"}]}}"}]`
	query := func(_ context.Context, _ string, _ string, into any) error {
		calls.Add(1)
		return json.Unmarshal([]byte(payload), into)
	}

	// Empty stamp on cold start must NOT hit an uninitialized zero-value entry and return empty rows.
	texts, cids, _, hasDB, err := cache.ReadDB(home, db1, time.Second, func(string) string { return "" }, query)
	if err != nil || !hasDB || !reflect.DeepEqual(texts["t1"], []string{"queued"}) || !reflect.DeepEqual(cids["t1"], []string{"c1"}) {
		t.Fatalf("cold empty-stamp read = %v %v hasDB=%v err=%v", texts, cids, hasDB, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// Subsequent empty-stamp read must still re-query rather than serving stale un-statted rows.
	payload = `[{"thread_id":"t1","payload_json":"{\"UserInput\":{\"client_id\":\"c2\",\"content\":[{\"type\":\"text\",\"text\":\"updated\"}]}}"}]`
	texts2, cids2, _, hasDB2, err := cache.ReadDB(home, db1, time.Second, func(string) string { return "" }, query)
	if err != nil || !hasDB2 || !reflect.DeepEqual(texts2["t1"], []string{"updated"}) || !reflect.DeepEqual(cids2["t1"], []string{"c2"}) {
		t.Fatalf("second empty-stamp read = %v %v hasDB=%v err=%v", texts2, cids2, hasDB2, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}

	// Non-empty stamp caches rows for db1, but switching to db2 with the same stamp must invalidate and re-query.
	texts3, _, _, _, err := cache.ReadDB(home, db1, time.Second, func(string) string { return "same-stamp" }, query)
	if err != nil || !reflect.DeepEqual(texts3["t1"], []string{"updated"}) || calls.Load() != 3 {
		t.Fatalf("db1 stamped read = %v err=%v calls=%d", texts3, err, calls.Load())
	}
	payload = `[{"thread_id":"t1","payload_json":"{\"UserInput\":{\"client_id\":\"c3\",\"content\":[{\"type\":\"text\",\"text\":\"from-db2\"}]}}"}]`
	texts4, cids4, _, _, err := cache.ReadDB(home, db2, time.Second, func(string) string { return "same-stamp" }, query)
	if err != nil || !reflect.DeepEqual(texts4["t1"], []string{"from-db2"}) || !reflect.DeepEqual(cids4["t1"], []string{"c3"}) || calls.Load() != 4 {
		t.Fatalf("db2 switch read = %v %v err=%v calls=%d", texts4, cids4, err, calls.Load())
	}
}

func TestNativeCacheSeparatesStructuredInternalRows(t *testing.T) {
	var cache codexqueue.NativeCache
	internal := prompts.RelayMessageText("supervision", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-native")
	rows := []map[string]any{
		{"thread_id": "t1", "payload_json": mustNativePayload(t, "s0", internal)},
		{"thread_id": "t1", "payload_json": mustNativePayload(t, "u0", "A")},
		{"thread_id": "t1", "payload_json": mustNativePayload(t, "s1", internal)},
		{"thread_id": "t1", "payload_json": mustNativePayload(t, "u1", "B")},
	}
	query := func(_ context.Context, _ string, _ string, into any) error {
		raw, _ := json.Marshal(rows)
		return json.Unmarshal(raw, into)
	}
	texts, cids, hidden, _, err := cache.ReadDB("home", "queue.sqlite", time.Second, func(string) string { return "stamp" }, query)
	if err != nil || !reflect.DeepEqual(texts["t1"], []string{"A", "B"}) || !reflect.DeepEqual(cids["t1"], []string{"s0", "u0", "s1", "u1"}) || hidden["t1"] != 2 {
		t.Fatalf("texts=%q cids=%q internal=%d err=%v", texts, cids, hidden["t1"], err)
	}
}

func TestHiddenNativeClientIDVetoesWithdrawalVerification(t *testing.T) {
	internal := prompts.RelayMessageText("supervision", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-native")
	rows := []map[string]any{
		{"thread_id": "t1", "payload_json": mustNativePayload(t, "cid-s0", internal)},
		{"thread_id": "t1", "payload_json": mustNativePayload(t, "cid-u0", "A")},
	}
	query := func(_ context.Context, _ string, _ string, into any) error {
		raw, _ := json.Marshal(rows)
		return json.Unmarshal(raw, into)
	}
	var cache codexqueue.NativeCache
	_, clientIDs, _, _, err := cache.ReadDB("home", "queue.sqlite", time.Second, func(string) string { return "stamp" }, query)
	if err != nil || !slices.Equal(clientIDs["t1"], []string{"cid-s0", "cid-u0"}) {
		t.Fatalf("client IDs=%v err=%v", clientIDs["t1"], err)
	}

	var withdrawals codexqueue.Withdrawals
	withdrawals.NoteQueued("s1", "home", "t1", "cid-s0", codexqueue.SourceSQLite, time.Now())
	// The first snapshot contains only the visible ID, as it did before the fix. Verification must
	// re-read the complete native IDs and find the still-queued hidden supervision submission.
	candidates := withdrawals.ObserveSnapshot("s1", "home", "t1", []string{"cid-u0"}, codexqueue.SourceSQLite, true, time.Now(), time.Hour, nil)
	if len(candidates) != 1 {
		t.Fatalf("candidates=%d, want one hidden departure to verify", len(candidates))
	}
	stillQueued := func(candidate codexqueue.Candidate) (bool, bool) {
		return slices.Contains(clientIDs[candidate.ThreadID()], candidate.ClientMsgID()), true
	}
	withdrawn := false
	withdrawals.VerifyDeparture(candidates[0], []time.Duration{0},
		func(string, string) (bool, bool, bool) { return false, false, true }, stillQueued,
		func(string, string) bool { return false },
		func(string, string, func(time.Time) bool) { withdrawn = true })
	ids := withdrawals.MergeWithdrawn("s1", nil, nil, time.Now())
	if withdrawn || len(ids) != 0 {
		t.Fatalf("hidden queued ID was withdrawn: callback=%v ids=%v", withdrawn, []wireids.ClientMsgID(ids))
	}
}

func mustNativePayload(t *testing.T, id, text string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"UserInput": map[string]any{"client_id": id, "content": []map[string]string{{"type": "text", "text": text}}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
