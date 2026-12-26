package taskcaps

import (
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestChangesCloseTogetherArePushedOnceWithTheLastState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n FeatureNotifier
		var state atomic.Int64
		pushed := make(chan int64, 8)
		for range 5 {
			state.Add(1)
			n.Changed(func() { pushed <- state.Load() })
		}
		if got := <-pushed; got != 5 {
			t.Fatalf("pushed %d, want the last state", got)
		}
		select {
		case got := <-pushed:
			t.Fatalf("pushed %d as well, want one push", got)
		case <-time.After(10 * featuresDelay):
		}
		state.Add(1)
		n.Changed(func() { pushed <- state.Load() })
		if got := <-pushed; got != 6 {
			t.Fatalf("pushed %d, want a later change on its own", got)
		}
	})
}

// A push that has read the state cannot cover a change made after that, and must not finish after the one that does.
func TestAChangeDuringAPushGetsAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n FeatureNotifier
		var state atomic.Int64
		reading, finish, pushed := make(chan int64), make(chan bool), make(chan int64, 8)
		push := func() {
			read := state.Load()
			reading <- read
			<-finish // a slow database
			pushed <- read
		}
		state.Store(1)
		n.Changed(push)
		<-reading
		state.Store(2)
		n.Changed(push)
		select {
		case <-reading:
			t.Fatal("two pushes ran at once")
		case <-time.After(10 * featuresDelay):
		}
		finish <- true
		select {
		case <-reading:
		case <-time.After(10 * featuresDelay):
			t.Fatal("the change during a push was dropped")
		}
		finish <- true
		if first, last := <-pushed, <-pushed; first != 1 || last != 2 {
			t.Fatalf("pushed %d then %d, want 1 then 2", first, last)
		}
	})
}

func TestToldFeaturesSaysOnlyWhatIsNew(t *testing.T) {
	var told ToldFeatures
	owner := assistantwire.UIPlacementOwnerRef{Kind: assistantwire.UIPlacementOwnerKindHubPublic, HubScope: "hub", ManagerID: "layouts"}
	for _, step := range []struct {
		name     string
		features []string
		owner    assistantwire.UIPlacementOwnerRef
		want     string
	}{
		{"first", []string{"a"}, owner, `{"type":"features_changed","features":["a"],"ui_placements_owner":{`},
		{"the same", []string{"a"}, owner, ""},
		{"more", []string{"a", "b"}, owner, `"features":["a","b"]`},
		{"fewer", []string{"b"}, owner, `"features":["b"]`},
		{"without an owner", []string{"b"}, assistantwire.UIPlacementOwnerRef{}, `{"type":"features_changed","features":["b"]}`},
	} {
		got := string(told.Update(step.features, step.owner))
		if (step.want == "") != (got == "") || !strings.Contains(got, step.want) {
			t.Errorf("%s: %q, want %q", step.name, got, step.want)
		}
	}
}
