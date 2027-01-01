package db

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"
)

func turnResumeTestRow(t *testing.T, d *DB, input string) (TurnExecution, TurnResumeFence) {
	t.Helper()
	ctx := t.Context()
	if err := d.AdoptConversation(ctx, "root-machine", "root-chat", "segment-1", "claude", "source-one"); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("owner text"))
	if err := d.RecordOwnerTurnInput(ctx, "root-machine", "root-chat", input, 1, hash[:], nil, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := d.RecoverableTurns(ctx, "root-machine", "root-chat", 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("turn rows=%d err=%v", len(rows), err)
	}
	turn := rows[0]
	if ok, err := d.MarkTurnCheckpoint(ctx, turn, 42, "u12#0#42", TurnRecoverable, ""); err != nil || !ok {
		t.Fatalf("checkpoint: ok=%v err=%v", ok, err)
	}
	turn.CheckpointSeq, turn.CheckpointRef, turn.State = 42, "u12#0#42", TurnRecoverable
	fence := TurnResumeFence{
		Machine: turn.Machine, Session: turn.Session, ClientMsgID: input,
		Epoch: 1, SegmentID: turn.SegmentID, SegmentMachine: turn.SegmentMachine, SegmentSession: turn.SegmentSession,
		OwnerGeneration: turn.OwnerGeneration, StopGeneration: turn.StopGeneration,
		CheckpointSeq: 42, CheckpointRef: "u12#0#42",
	}
	return turn, fence
}

func TestTurnResumeClaimOnceAndStop(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	_, fence := turnResumeTestRow(t, d, "owner-1")
	claim, err := d.ClaimTurnResume(ctx, fence, "token-1", time.Minute)
	if err != nil || claim == nil || claim.Reason != TurnClaimOK {
		t.Fatalf("first claim: %+v %v", claim, err)
	}
	if claim.Turn.AutoResumeCount != 1 {
		t.Fatalf("auto resume count = %d", claim.Turn.AutoResumeCount)
	}
	if ok, err := d.TurnResumeDispatchCurrent(ctx, fence, "token-1"); err != nil || !ok {
		t.Fatalf("dispatch fence after claim: %v %v", ok, err)
	}
	again, err := d.ClaimTurnResume(ctx, fence, "token-2", time.Minute)
	if err != nil || again == nil || again.Reason != TurnClaimBudget {
		t.Fatalf("second claim: %+v %v", again, err)
	}
	if ok, err := d.TurnResumeDispatchCurrent(ctx, fence, "token-1"); err != nil || !ok {
		t.Fatalf("a duplicate claim revoked the winning sender: %v %v", ok, err)
	}
}

func TestFinishTurnWithNoticeRollsBackAndPersistsOnce(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, _ := turnResumeTestRow(t, d, "owner-1")
	notice := FeedRow{ID: "retry-owner-1", Conversation: turn.Session, At: time.Now().UTC(), Kind: "notice", Body: json.RawMessage(`{`)}
	if settled, inserted, err := d.FinishTurnWithNotice(ctx, turn, "interrupted", notice); settled || inserted || err == nil {
		t.Fatalf("invalid notice committed: settled=%t inserted=%t err=%v", settled, inserted, err)
	}
	rows, err := d.RecoverableTurns(ctx, turn.Machine, turn.Session, 10)
	if err != nil || len(rows) != 1 || rows[0].State != TurnRecoverable {
		t.Fatalf("failed notice left no recoverable turn: rows=%v err=%v", rows, err)
	}
	notice.Body = json.RawMessage(`{"text":"This turn was interrupted by a restart. Try sending your message again."}`)
	for _, want := range []bool{true, false} {
		if settled, inserted, err := d.FinishTurnWithNotice(ctx, turn, "interrupted", notice); err != nil || settled != want || inserted != want {
			t.Fatalf("finish with notice: settled=%t inserted=%t want=%t err=%v", settled, inserted, want, err)
		}
	}
	feed, err := d.Feed(ctx, turn.Session, time.Time{}, 10)
	if err != nil || len(feed) != 1 || feed[0].ID != notice.ID || feed[0].Kind != notice.Kind {
		t.Fatalf("feed reload: %v, %v", feed, err)
	}
}

func TestFinishTurnWithNoticeRejectsObsoleteTurns(t *testing.T) {
	for _, mode := range []string{"new input", "stop", "epoch", "deleted"} {
		t.Run(mode, func(t *testing.T) {
			d, _ := historyDB(t)
			ctx := t.Context()
			turn, _ := turnResumeTestRow(t, d, "owner-1")
			var err error
			switch mode {
			case "new input":
				err = d.RecordOwnerTurnInput(ctx, turn.Machine, turn.Session, "owner-2", turn.Epoch, nil, nil, nil)
			case "stop":
				err = d.RecordTurnStop(ctx, turn.Machine, turn.Session)
			case "epoch":
				_, err = d.pool.Exec(ctx, `UPDATE logical_conversations SET epoch=epoch+1 WHERE machine_id=$1 AND session_id=$2`, turn.Machine, turn.Session)
			case "deleted":
				_, err = d.pool.Exec(ctx, `UPDATE logical_conversations SET deleted_at=now() WHERE machine_id=$1 AND session_id=$2`, turn.Machine, turn.Session)
			}
			if err != nil {
				t.Fatal(err)
			}
			if settled, inserted, err := d.FinishTurnWithNotice(ctx, turn, "interrupted", FeedRow{ID: "stale", At: time.Now(), Kind: "notice"}); err != nil || settled || inserted {
				t.Fatalf("stale notice: settled=%t inserted=%t err=%v", settled, inserted, err)
			}
			if feed, err := d.Feed(ctx, turn.Session, time.Time{}, 10); err != nil || len(feed) != 0 {
				t.Fatalf("stale turn leaked a feed notice: %v %v", feed, err)
			}
		})
	}
}

func TestTurnResumeNewInputAndStopRevokeClaim(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{{"new input", false}, {"stop", true}} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := historyDB(t)
			ctx := t.Context()
			turn, fence := turnResumeTestRow(t, d, "owner-1")
			if tc.stop {
				if err := d.RecordTurnStop(ctx, turn.Machine, turn.Session); err != nil {
					t.Fatal(err)
				}
			} else {
				nextHash := sha256.Sum256([]byte("newer"))
				if err := d.RecordOwnerTurnInput(ctx, turn.Machine, turn.Session, "owner-2", 1, nextHash[:], nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if ok, err := d.TurnResumeDispatchCurrent(ctx, fence, "token-old"); err != nil || ok {
				t.Fatalf("revoked dispatch fence: ok=%v err=%v", ok, err)
			}
			claim, err := d.ClaimTurnResume(ctx, fence, "token-new", time.Minute)
			if err != nil || claim == nil || claim.Reason == TurnClaimOK || !claim.Permanent {
				t.Fatalf("revoked claim: %+v %v", claim, err)
			}
		})
	}
}

func TestTurnResumePendingApprovalWaits(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	_, fence := turnResumeTestRow(t, d, "owner-1")
	_, err := d.pool.Exec(ctx, `INSERT INTO interactions(id,machine_id,session_id,kind,payload,status)
	 VALUES('ix-pending','root-machine','root-chat','permission','{}'::jsonb,'pending')`)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := d.ClaimTurnResume(ctx, fence, "token-1", time.Minute)
	if err != nil || claim == nil || claim.Reason != TurnClaimApproval || claim.Permanent {
		t.Fatalf("approval claim: %+v %v", claim, err)
	}
}

func TestTurnResumeCheckpointRejectsOldGeneration(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, _ := turnResumeTestRow(t, d, "owner-1")
	turn.Epoch = 99
	if ok, err := d.MarkTurnCheckpoint(ctx, turn, 43, "new", TurnRecoverable, ""); err != nil || ok {
		t.Fatalf("stale epoch checkpoint: ok=%v err=%v", ok, err)
	}
}

func TestTurnExecutionExists(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	if ok, err := d.TurnExecutionExists(ctx, "root-machine", "root-chat", "owner-1"); err != nil || ok {
		t.Fatalf("before record: ok=%v err=%v", ok, err)
	}
	turnResumeTestRow(t, d, "owner-1")
	if ok, err := d.TurnExecutionExists(ctx, "root-machine", "root-chat", "owner-1"); err != nil || !ok {
		t.Fatalf("after record: ok=%v err=%v", ok, err)
	}
	if ok, err := d.TurnExecutionExists(ctx, "root-machine", "root-chat", "missing"); err != nil || ok {
		t.Fatalf("missing id: ok=%v err=%v", ok, err)
	}
}

func TestTurnResumeSystemTurnClaimAndOwnerPreempt(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	if err := d.AdoptConversation(ctx, "root-machine", "root-chat", "seg-1", "agy|runtime:antigravity", "h1"); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("supervise digest"))
	if err := d.RecordSystemTurnInput(ctx, "root-machine", "root-chat", "sys-turn:sup-1", 1, hash[:], nil, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := d.RecoverableTurns(ctx, "root-machine", "root-chat", 10)
	if err != nil || len(rows) != 1 || rows[0].ClientMsgID != "sys-turn:sup-1" {
		t.Fatalf("recoverable system turns = %+v %v", rows, err)
	}
	turn := rows[0]
	if ok, err := d.MarkTurnCheckpoint(ctx, turn, 12, "item#12", TurnRecoverable, ""); err != nil || !ok {
		t.Fatalf("checkpoint: ok=%v err=%v", ok, err)
	}
	fence := TurnResumeFence{
		Machine: turn.Machine, Session: turn.Session, ClientMsgID: turn.ClientMsgID,
		Epoch: turn.Epoch, SegmentID: turn.SegmentID, SegmentMachine: turn.SegmentMachine, SegmentSession: turn.SegmentSession,
		OwnerGeneration: turn.OwnerGeneration, StopGeneration: turn.StopGeneration,
		CheckpointSeq: 12, CheckpointRef: "item#12",
	}
	claim, err := d.ClaimTurnResume(ctx, fence, "tok-sys-1", time.Minute)
	if err != nil || claim == nil || claim.Reason != TurnClaimOK || claim.Turn.AutoResumeCount != 1 {
		t.Fatalf("claim system turn: %+v %v", claim, err)
	}
	// A newer owner message revokes the active system turn claim.
	ownerHash := sha256.Sum256([]byte("new user question"))
	if err := d.RecordOwnerTurnInput(ctx, "root-machine", "root-chat", "owner-new", 1, ownerHash[:], nil, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.TurnResumeDispatchCurrent(ctx, fence, "tok-sys-1"); err != nil || ok {
		t.Fatalf("system claim must be revoked by owner input: ok=%v err=%v", ok, err)
	}
}

func TestTurnResumeSystemTurnDoesNotCancelActiveOwnerTurn(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	owner, fence := turnResumeTestRow(t, d, "owner-1")
	sysHash := sha256.Sum256([]byte("cron tick"))
	if err := d.RecordSystemTurnInput(ctx, owner.Machine, owner.Session, "sys-turn:cron-1", 1, sysHash[:], nil, nil); err != nil {
		t.Fatal(err)
	}
	// The unfinished owner turn must remain the sole latest input and claimable.
	if ok, err := d.TurnExecutionExists(ctx, owner.Machine, owner.Session, "sys-turn:cron-1"); err != nil || ok {
		t.Fatalf("system turn must not supersede active owner turn: ok=%v err=%v", ok, err)
	}
	claim, err := d.ClaimTurnResume(ctx, fence, "tok-owner", time.Minute)
	if err != nil || claim == nil || claim.Reason != TurnClaimOK {
		t.Fatalf("owner turn should remain claimable: %+v %v", claim, err)
	}
	// Once the owner turn settles, a new system turn IS recorded and recoverable.
	if ok, err := d.FinishTurnExecution(ctx, owner.Machine, owner.Session, owner.ClientMsgID, "tok-owner", TurnDone, "answered"); err != nil || !ok {
		t.Fatalf("finish owner turn: ok=%v err=%v", ok, err)
	}
	if err := d.RecordSystemTurnInput(ctx, owner.Machine, owner.Session, "sys-turn:cron-2", 1, sysHash[:], nil, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.TurnExecutionExists(ctx, owner.Machine, owner.Session, "sys-turn:cron-2"); err != nil || !ok {
		t.Fatalf("system turn after settled owner turn should be recorded: ok=%v err=%v", ok, err)
	}
}

func TestHoldTurnKeepsItsFirstTime(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, _ := turnResumeTestRow(t, d, "owner-1")
	if held, err := d.HoldTurn(ctx, turn, "waiting"); err != nil || !held {
		t.Fatalf("first hold: %v %v", held, err)
	}
	first, err := d.RecoverableTurns(ctx, turn.Machine, turn.Session, 10)
	if err != nil || len(first) != 1 || first[0].Reason != "waiting" || first[0].State != TurnRecoverable {
		t.Fatalf("held row = %+v err=%v", first, err)
	}
	if held, err := d.HoldTurn(ctx, turn, "waiting"); err != nil || held {
		t.Fatalf("repeated hold: %v %v", held, err)
	}
	again, err := d.RecoverableTurns(ctx, turn.Machine, turn.Session, 10)
	if err != nil || len(again) != 1 || !again[0].UpdatedAt.Equal(first[0].UpdatedAt) {
		t.Fatalf("repeated hold moved the wait: %+v err=%v", again, err)
	}
	if _, err := d.FinishTurnExecution(ctx, turn.Machine, turn.Session, turn.ClientMsgID, "", TurnDone, ""); err != nil {
		t.Fatal(err)
	}
	if held, err := d.HoldTurn(ctx, turn, "other"); err != nil || held {
		t.Fatalf("held a settled turn: %v %v", held, err)
	}
}

func TestInterruptedTurnsPagesUnfinishedRowsBeforeStart(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	for _, chat := range []string{"chat-a", "chat-b", "chat-c", "chat-done"} {
		if err := d.AdoptConversation(ctx, "m", chat, "segment-"+chat, "claude", "source-"+chat); err != nil {
			t.Fatal(err)
		}
		if err := d.RecordOwnerTurnInput(ctx, "m", chat, "owner-"+chat, 1, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.FinishTurnExecution(ctx, "m", "chat-done", "owner-chat-done", "", TurnDone, ""); err != nil {
		t.Fatal(err)
	}
	// Equal update times must not make a page boundary skip or repeat a row.
	if _, err := d.pool.Exec(ctx, `UPDATE conversation_turn_executions SET updated_at=now()`); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(time.Minute)
	var got []string
	var after TurnExecution
	for range 4 {
		rows, err := d.InterruptedTurns(ctx, started, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got = append(got, row.Session)
		}
		if len(rows) < 2 {
			break
		}
		after = rows[len(rows)-1]
	}
	if !slices.Equal(got, []string{"chat-a", "chat-b", "chat-c"}) {
		t.Fatalf("paged rows = %v", got)
	}
	if rows, err := d.InterruptedTurns(ctx, time.Now().Add(-time.Hour), TurnExecution{}, 2); err != nil || len(rows) != 0 {
		t.Fatalf("rows recorded after the start: %d err=%v", len(rows), err)
	}
}

// A continuation claimed by the current Hub incarnation must still be observed
// by the periodic sweep after it is interrupted again. The time fence applies
// only to unclaimed rows; claim_token identifies the live recovery state.
func TestInterruptedTurnsIncludesCurrentProcessClaimedResumingRow(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, fence := turnResumeTestRow(t, d, "owner-current-resume")
	claim, err := d.ClaimTurnResume(ctx, fence, "token-current", time.Minute)
	if err != nil || claim == nil || claim.Reason != TurnClaimOK {
		t.Fatalf("claim: %+v err=%v", claim, err)
	}
	// The row was created after the manager started: the old created_at < started
	// fence must exclude it, and only the claimed-resuming OR clause can include it.
	rows, err := d.InterruptedTurns(ctx, time.Now().Add(-time.Hour), TurnExecution{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ClientMsgID == turn.ClientMsgID {
			if row.State != TurnResuming || row.ClaimToken != "token-current" {
				t.Fatalf("row=%+v", row)
			}
			return
		}
	}
	t.Fatalf("claimed resuming row missing from current-process sweep: %+v", rows)
}

// A retryable refusal reopens a current-process row as recoverable without a
// claim token. The sweep must select exactly that refused state, but not a
// normal pending/running row created after the manager started.
func TestInterruptedTurnsIncludesCurrentProcessRefusedRow(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, fence := turnResumeTestRow(t, d, "owner-refused")
	claim, err := d.ClaimTurnResume(ctx, fence, "token-refused", time.Minute)
	if err != nil || claim == nil || claim.Reason != TurnClaimOK {
		t.Fatalf("claim: %+v err=%v", claim, err)
	}
	if ok, err := d.ReopenRefusedTurn(ctx, *claim.Turn); err != nil || !ok {
		t.Fatalf("reopen: ok=%v err=%v", ok, err)
	}

	if err := d.AdoptConversation(ctx, "m", "chat-pending", "segment-pending", "claude", "source-pending"); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordOwnerTurnInput(ctx, "m", "chat-pending", "owner-pending", 1, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	rows, err := d.InterruptedTurns(ctx, time.Now().Add(-time.Hour), TurnExecution{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var refused, pending bool
	for _, row := range rows {
		switch row.ClientMsgID {
		case turn.ClientMsgID:
			refused = true
			if row.State != TurnRecoverable || row.Reason != TurnResumeRefused || row.ClaimToken != "" {
				t.Fatalf("refused row=%+v", row)
			}
		case "owner-pending":
			pending = true
		}
	}
	if !refused || pending {
		t.Fatalf("refused=%v pending=%v, rows=%+v", refused, pending, rows)
	}
}

// MarkTurnCheckpoint can leave a current-process row recoverable with an empty
// reason after the checkpoint itself succeeds but the immediate claim is
// deferred. The sweep must select every recoverable row, while ordinary
// current-process pending/running rows stay excluded.
func TestInterruptedTurnsIncludesCurrentProcessCheckpointedRecoverableRow(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, _ := turnResumeTestRow(t, d, "owner-checkpointed")

	if err := d.AdoptConversation(ctx, "m", "chat-pending", "segment-pending", "claude", "source-pending"); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordOwnerTurnInput(ctx, "m", "chat-pending", "owner-pending", 1, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	rows, err := d.InterruptedTurns(ctx, time.Now().Add(-time.Hour), TurnExecution{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var checkpointed, pending bool
	for _, row := range rows {
		switch row.ClientMsgID {
		case turn.ClientMsgID:
			checkpointed = true
			if row.State != TurnRecoverable || row.Reason != "" || row.ClaimToken != "" {
				t.Fatalf("checkpointed row=%+v", row)
			}
		case "owner-pending":
			pending = true
		}
	}
	if !checkpointed || pending {
		t.Fatalf("checkpointed=%v pending=%v, rows=%+v", checkpointed, pending, rows)
	}
}

// A refusal before delivery allows one further claim; the count and the reason are the row's,
// so any later manager reads the same budget.
func TestReopenRefusedTurnAllowsOneMoreClaim(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	turn, fence := turnResumeTestRow(t, d, "owner-1")
	for attempt, token := range []string{"token-1", "token-2"} {
		claim, err := d.ClaimTurnResume(ctx, fence, token, time.Minute)
		if err != nil || claim == nil || claim.Reason != TurnClaimOK || claim.Turn.AutoResumeCount != 1 || claim.Turn.Attempt != attempt+1 {
			t.Fatalf("claim %d: %+v %v", attempt+1, claim, err)
		}
		stale := turn
		stale.ClaimToken = "another-token"
		if ok, err := d.ReopenRefusedTurn(ctx, stale); err != nil || ok {
			t.Fatalf("a stale claim reopened the turn: %v %v", ok, err)
		}
		turn.ClaimToken = token
		if ok, err := d.ReopenRefusedTurn(ctx, turn); err != nil || ok != (attempt == 0) {
			t.Fatalf("reopen after attempt %d = %v %v", attempt+1, ok, err)
		}
	}
	if claim, err := d.ClaimTurnResume(ctx, fence, "token-3", time.Minute); err != nil || claim.Reason != TurnClaimBudget {
		t.Fatalf("third claim: %+v %v", claim, err)
	}
	if err := d.RecordTurnStop(ctx, turn.Machine, turn.Session); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ReopenRefusedTurn(ctx, turn); err != nil || ok {
		t.Fatalf("a stopped turn was reopened: %v %v", ok, err)
	}
}

func TestInterruptedContinuationClaimRace(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	_, fence := turnResumeTestRow(t, d, "owner-1")
	type result struct {
		token string
		claim *TurnResumeClaim
		err   error
	}
	var tokens []string
	for round, candidates := range [][2]string{{"a1", "b1"}, {"a2", "b2"}, {"a3", "b3"}, {"a4", "b4"}} {
		start := make(chan struct{})
		results := make(chan result, 2)
		for _, token := range candidates {
			go func(f TurnResumeFence, token string) {
				<-start
				claim, err := d.ClaimTurnResume(ctx, f, token, time.Minute)
				results <- result{token, claim, err}
			}(fence, token)
		}
		close(start)
		winner := ""
		for range candidates {
			r := <-results
			tokens = append(tokens, r.token)
			if r.err != nil || r.claim == nil {
				t.Fatalf("round %d: %v, %v", round+1, r.claim, r.err)
			}
			if r.claim.Reason == TurnClaimBudget {
				continue
			}
			if r.claim.Reason != TurnClaimOK || winner != "" || r.claim.Turn.ResumeClaims() != round+1 {
				t.Fatalf("round %d: previous winner %q, claim %+v", round+1, winner, r.claim)
			}
			winner = r.token
		}
		if (winner != "") != (round < 3) {
			t.Fatalf("round %d winner=%q", round+1, winner)
		}
		if winner != "" {
			fence.PreviousClaimToken = winner
		}
		for _, token := range tokens {
			ok, err := d.TurnResumeDispatchCurrent(ctx, fence, token)
			if err != nil || ok != (token == fence.PreviousClaimToken) {
				t.Fatalf("round %d: token %q dispatch=%t err=%v", round+1, token, ok, err)
			}
		}
		t.Logf("round %d: two contenders, new winner=%q, only %q can dispatch", round+1, winner, fence.PreviousClaimToken)
	}
}

func TestReviewLegacyResumeBudget(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	_, f := turnResumeTestRow(t, d, "owner-1")
	_, err := d.pool.Exec(ctx, `UPDATE conversation_turn_executions SET state='resuming',attempt=0,auto_resume_count=1,claim_token='prior' WHERE client_msg_id='owner-1'`)
	if err != nil {
		t.Fatal(err)
	}
	f.PreviousClaimToken = "prior"
	for i := 2; i <= 4; i++ {
		token := fmt.Sprint("next", i)
		c, err := d.ClaimTurnResume(ctx, f, token, time.Minute)
		if err != nil || c == nil {
			t.Fatal(err)
		}
		if i == 4 && c.Reason == TurnClaimBudget {
			return
		}
		if c.Reason != TurnClaimOK {
			t.Fatal(c.Reason)
		}
		ok, err := d.TurnResumeDispatchCurrent(ctx, f, token)
		if err != nil || !ok {
			t.Fatal("invalid permission", err)
		}
		t.Logf("reservation=%d ledger=%d dispatch=%t", i, c.Turn.ResumeClaims(), ok)
		var persisted int
		if err := d.pool.QueryRow(ctx, "SELECT attempt FROM conversation_turn_executions WHERE client_msg_id=$1", f.ClientMsgID).Scan(&persisted); err != nil {
			t.Fatal(err)
		}
		if c.Turn.ResumeClaims() != i || c.Turn.Attempt != persisted || i == 4 {
			t.Errorf("reservation %d: got %d, persisted %d", i, c.Turn.ResumeClaims(), persisted)
		}
		f.PreviousClaimToken = token
	}
}

func TestReviewLateRoutedDecision(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	_, f := turnResumeTestRow(t, d, "owner-1")
	for _, token := range []string{"first", "second"} {
		c, err := d.ClaimTurnResume(ctx, f, token, time.Minute)
		if err != nil || c == nil || c.Reason != TurnClaimOK {
			t.Fatal(c, err)
		}
		f.PreviousClaimToken = token
	}
	_, err := d.pool.Exec(ctx, `INSERT INTO interactions(id,machine_id,session_id,kind,payload,status) VALUES('pending','other','prior-chat','permission','{}'::jsonb,'pending');
 INSERT INTO conversation_interaction_routes(interaction_id,logical_machine,logical_session,machine_id,session_id,epoch,pending)
 VALUES('pending','root-machine','root-chat','other','prior-chat',1,true)`)
	if err != nil {
		t.Fatal(err)
	}
	a, err := d.TurnResumeDispatchCurrent(ctx, f, "second")
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.TurnResumeCheckByToken(ctx, f.Machine, f.Session, f.ClientMsgID, "second")
	if err != nil {
		t.Fatal(err)
	}
	c, err := d.ClaimTurnResume(ctx, f, "third", time.Minute)
	if err != nil || c == nil || c.Reason != TurnClaimApproval {
		t.Fatal(c, err)
	}
	if a || b {
		t.Fatalf("pending routed interaction: claim=%q manager=%t node=%t", c.Reason, a, b)
	}
}

func TestReviewRefusedBudgetSQL(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	_, f := turnResumeTestRow(t, d, "owner-1")
	for i := 1; i <= 4; i++ {
		token := fmt.Sprint("t", i)
		c, err := d.ClaimTurnResume(ctx, f, token, time.Minute)
		if err != nil || c == nil {
			t.Fatal(err)
		}
		if i == 4 {
			if c.Reason != TurnClaimBudget {
				t.Fatal("fourth allowed")
			}
			return
		}
		if c.Reason != TurnClaimOK || c.Turn.ResumeClaims() != i {
			t.Fatal(c)
		}
		if i == 1 {
			if ok, err := d.ReopenRefusedTurn(ctx, *c.Turn); err != nil || !ok {
				t.Fatal("refusal", err)
			}
		} else {
			f.PreviousClaimToken = token
		}
	}
}

func TestTurnFirstOwnerInputSurvivesRegistrationRetry(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	if err := d.AdoptConversation(ctx, "box", "chat", "segment", "claude", "source"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		first bool
	}{{"opening", true}, {"later", false}} {
		record := d.RecordOwnerTurnInput
		if tc.first {
			record = d.RecordFirstOwnerTurnInput
		}
		if err := record(ctx, "box", "chat", tc.id, 1, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := d.RecordOwnerTurnInput(ctx, "box", "chat", tc.id, 1, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		rows, err := d.RecoverableTurns(ctx, "box", "chat", 10)
		if err != nil || len(rows) != 1 || rows[0].ClientMsgID != tc.id || rows[0].FirstOwnerInput != tc.first {
			t.Fatalf("after %s retry: rows=%+v err=%v", tc.id, rows, err)
		}
	}
}
