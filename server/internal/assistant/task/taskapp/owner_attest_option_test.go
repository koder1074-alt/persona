package taskapp

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestAttestationMatches(t *testing.T) {
	var rev int64 = 7
	att := assistantwire.TodoOwnerAttestation{
		CompletionMode: "verified", Gate: DeliveryGateLive,
		DeliveryPrs: []string{"https://example.com/r/1"}, DeliveryIssues: []string{"https://example.com/i/2"},
		PrHeads: map[string]string{"https://example.com/r/1": "abc"}, RepoRevision: int(rev), AttestedAt: time.Now(),
	}
	cases := []struct {
		name   string
		mode   assistantwire.CompletionMode
		gate   string
		prs    []string
		issues []string
		heads  map[string]string
		rev    *int64
		want   bool
	}{
		{"same", assistantwire.CompletionModeVerified, DeliveryGateLive, att.DeliveryPrs, att.DeliveryIssues, att.PrHeads, &rev, true},
		{"different pr", assistantwire.CompletionModeVerified, DeliveryGateLive, []string{"r/2"}, nil, nil, nil, false},
		{"head moved", assistantwire.CompletionModeVerified, DeliveryGateLive, att.DeliveryPrs, nil, map[string]string{"r/1": "def"}, nil, false},
		{"mode changed", assistantwire.CompletionModeInherit, DeliveryGateLive, att.DeliveryPrs, nil, nil, nil, false},
		{"revision changed", assistantwire.CompletionModeVerified, DeliveryGateLive, att.DeliveryPrs, nil, nil, ptr64(8), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AttestationMatches(att, string(tc.mode), tc.gate, tc.prs, tc.issues, tc.heads, tc.rev); got != tc.want {
				t.Fatalf("Matches=%v want %v", got, tc.want)
			}
		})
	}
	emptyAtt := assistantwire.TodoOwnerAttestation{
		CompletionMode: "verified", Gate: DeliveryGateLive, RepoRevision: int(rev), AttestedAt: time.Now(),
	}
	for _, tc := range []struct {
		name string
		mode assistantwire.CompletionMode
		gate string
		prs  []string
		rev  *int64
		want bool
	}{
		{"empty PRs match", assistantwire.CompletionModeVerified, DeliveryGateLive, nil, &rev, true},
		{"empty PRs slice match", assistantwire.CompletionModeVerified, DeliveryGateLive, []string{}, &rev, true},
		{"added PR invalidates empty snapshot", assistantwire.CompletionModeVerified, DeliveryGateLive, []string{"https://example.com/r/1"}, &rev, false},
		{"mode drift invalidates empty snapshot", assistantwire.CompletionModeLanded, DeliveryGateLive, nil, &rev, false},
		{"revision drift invalidates empty snapshot", assistantwire.CompletionModeVerified, DeliveryGateLive, nil, ptr64(8), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AttestationMatches(emptyAtt, string(tc.mode), tc.gate, tc.prs, nil, nil, tc.rev); got != tc.want {
				t.Fatalf("empty snapshot Matches=%v want %v", got, tc.want)
			}
		})
	}
}

func ptr64(v int64) *int64 { return &v }

func TestLiftableUnverifiedOnly(t *testing.T) {
	if !LiftableUnverified(assistantwire.CompletionModeVerified, "unverified", true, true) {
		t.Fatal("merged verified unverified with attestation must lift")
	}
	for _, tc := range []struct {
		mode   assistantwire.CompletionMode
		state  string
		merged bool
		att    bool
	}{
		{assistantwire.CompletionModeVerified, "unverified", false, true},
		{assistantwire.CompletionModeVerified, "out", true, true},
		{assistantwire.CompletionModeVerified, "unverified", true, false},
		{assistantwire.CompletionModeInherit, "unverified", true, true},
	} {
		if LiftableUnverified(tc.mode, tc.state, tc.merged, tc.att) {
			t.Fatalf("must not lift %+v", tc)
		}
	}
}

func TestLiftableMissingPR(t *testing.T) {
	for _, mode := range []assistantwire.CompletionMode{
		assistantwire.CompletionModeDraft,
		assistantwire.CompletionModeReady,
		assistantwire.CompletionModeLanded,
		assistantwire.CompletionModeVerified,
	} {
		if !LiftableMissingPR(mode, true) {
			t.Fatalf("snapshot attestation must lift missing PR for %s", mode)
		}
		if LiftableMissingPR(mode, false) {
			t.Fatalf("missing attestation must not lift missing PR for %s", mode)
		}
	}
	for _, mode := range []assistantwire.CompletionMode{"", assistantwire.CompletionModeInherit} {
		if LiftableMissingPR(mode, true) {
			t.Fatalf("non-PR mode %q must not lift", mode)
		}
	}
}

func TestIsAttestationOption(t *testing.T) {
	for _, label := range []string{"通过，结项", "通过，结案", "通过,结案", "通过并结案", "确认结案", "同意结案", "可以结案", "结案", "Approve and close", "承認してクローズ"} {
		if !IsAttestationOption(WhyOwnerAcceptance, assistantwire.TodoDecisionOption{Label: label}) {
			t.Errorf("%q should attest by label", label)
		}
	}
	if !IsAttestationOption(WhyOwnerAcceptance, assistantwire.TodoDecisionOption{Label: "Custom", AttestsDelivery: true}) {
		t.Fatal("explicit flag must attest")
	}
	for _, label := range []string{"Request edits", "不结案", "暂不结案"} {
		if IsAttestationOption(WhyOwnerAcceptance, assistantwire.TodoDecisionOption{Label: label}) {
			t.Fatalf("negative option %q must not attest", label)
		}
	}
	if IsAttestationOption("priority", assistantwire.TodoDecisionOption{Label: "通过，结项"}) {
		t.Fatal("non-acceptance why must not attest")
	}
	if IsAttestationOption("priority", assistantwire.TodoDecisionOption{Label: "确认结案"}) {
		t.Fatal("non-acceptance why must not attest for 结案")
	}
}

func TestOnlyTheOwnersPressAttests(t *testing.T) {
	approve := assistantwire.TodoDecisionOption{Label: "Approve and close"}
	for _, c := range []struct{ press, byDefault, want bool }{{true, false, true}, {false, false, false}, {true, true, false}, {false, true, false}} {
		if got := AnswerAttests(c.press, c.byDefault, WhyOwnerAcceptance, approve); got != c.want {
			t.Errorf("owner press %v, default %v: attests %v, want %v", c.press, c.byDefault, got, c.want)
		}
	}
}

func TestDeliveryChangeReason(t *testing.T) {
	mode := assistantwire.CompletionModeVerified
	base := func() (assistantwire.CompletionMode, string, bool, []string, []string, map[string]string, *int64, bool, string, []string) {
		return mode, DeliveryGateLive, true, []string{"r1"}, nil, nil, nil, true, "r1", []string{"r1"}
	}
	bm, bg, bs, bp, bi, bh, br, bst, bspr, bsprs := base()
	am, ag, as, ap, ai, ah, ar, ast, aspr, asprs := base()
	if got := DeliveryChangeReason(bm, bg, bs, bp, bi, bh, br, bst, bspr, bsprs, am, ag, as, ap, ai, ah, ar, ast, aspr, asprs); got != "" {
		t.Fatalf("same snapshot changed: %q", got)
	}
	am = assistantwire.CompletionModeInherit
	if got := DeliveryChangeReason(bm, bg, bs, bp, bi, bh, br, bst, bspr, bsprs, am, ag, as, ap, ai, ah, ar, ast, aspr, asprs); got != "completion" {
		t.Fatalf("mode change = %q", got)
	}
}
