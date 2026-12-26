package meetingbook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/recordingwire"
)

// sweepHost is the host's side of a sweep: its origin records and the node that is asked to delete rooms.
type sweepHost struct {
	MeetingRoomHost
	origins    map[string]recordingwire.ConversationOrigin
	unreadable bool
	offline    bool
	asked      []string // session ids
	dirs       []string
	guests     []string // dropped
}

func (h *sweepHost) ConversationOrigins() (map[string]recordingwire.ConversationOrigin, bool) {
	return h.origins, !h.unreadable
}
func (h *sweepHost) Call(_ context.Context, machine, method string, params, _ any) error {
	p := params.(map[string]any)
	if machine != "m1" || method != assistantwire.DeviceAssistantGuestDelete {
		return errors.New("unexpected call")
	}
	h.asked = append(h.asked, p["session_id"].(string))
	h.dirs = append(h.dirs, p["dir"].(string))
	if h.offline {
		return errors.New("offline")
	}
	return nil
}
func (h *sweepHost) GuestDrop(_ context.Context, id string) error {
	h.guests = append(h.guests, id)
	return nil
}
func (h *sweepHost) OriginDrop(_ context.Context, id string) { delete(h.origins, id) }
func (h *sweepHost) SessionsChanged(string)                  {}
func (h *sweepHost) Logf(string, ...any)                     {}

type sweepBench struct {
	engine  *kb.Engine
	host    *sweepHost
	runtime *RecordingRuntime
}

func newSweepBench(t *testing.T) *sweepBench {
	t.Helper()
	store, err := kb.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host := &sweepHost{origins: map[string]recordingwire.ConversationOrigin{}}
	ports := (&Ports{}).WithC5c2Assistant(NewC5c2Assistant(host, C5c2Deps{RoomHost: host}))
	runtime := NewRecordingRuntime(true, WriterCandidate, ports)
	runtime.BindCandidateRun("run-1", 1)
	runtime.SetCandidateReady("run-1", 1, true)
	return &sweepBench{engine: &kb.Engine{Store: store}, host: host, runtime: runtime}
}

func (b *sweepBench) origin(session, recording string) {
	b.host.origins[session] = recordingwire.ConversationOrigin{Machine: "m1", Origin: c5c2OriginMeeting, Ref: recording}
}

const sweepRecID = "33333333-3333-4333-8333-333333333333"

func (b *sweepBench) recording(t *testing.T, change func(*recordingwire.Recording), room *recordingwire.MeetingRoom) {
	t.Helper()
	now := time.Now().UTC()
	rec := recordingwire.Recording{ID: sweepRecID, Kind: kb.RecordingMeeting, StartedAt: now.Add(-time.Hour), Updated: now}
	if change != nil {
		change(&rec)
	}
	writeRecordingFile(t, b.engine.Store, sweepRecID, "meta.json", rec)
	writeRecordingFile(t, b.engine.Store, sweepRecID, "meeting.json", recordingwire.Meeting{Room: room})
}

func ended(r *recordingwire.Recording) { at := time.Now().UTC(); r.EndedAt, r.Complete = &at, true }
func trimmed(r *recordingwire.Recording) {
	ended(r)
	at := time.Now().UTC()
	r.TrimmedAt = &at
}

func namedRoom(session string) *recordingwire.MeetingRoom {
	return &recordingwire.MeetingRoom{State: recordingwire.RoomReady, Started: true, MachineID: "m1", SessionID: session}
}

func TestSweepRoomsDeletesOnlyRoomsLeftBehind(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *sweepBench)
		want  []string
	}{
		{"deleted recording", func(t *testing.T, b *sweepBench) {
			b.recording(t, ended, namedRoom("room"))
			if _, err := b.engine.DeleteRecording(sweepRecID, time.Now()); err != nil {
				t.Fatal(err)
			}
			b.origin("room", sweepRecID)
		}, []string{"room"}},
		{"recording gone with its retention", func(_ *testing.T, b *sweepBench) { b.origin("room", sweepRecID) }, []string{"room"}},
		{"trimmed", func(t *testing.T, b *sweepBench) {
			b.recording(t, trimmed, namedRoom("room"))
			b.origin("room", sweepRecID)
		}, []string{"room"}},
		{"trimmed, without an origin record", func(t *testing.T, b *sweepBench) { b.recording(t, trimmed, namedRoom("room")) }, []string{"room"}},
		{"trimmed, room not named", func(t *testing.T, b *sweepBench) {
			b.recording(t, trimmed, nil)
			b.origin("room", sweepRecID)
		}, []string{"room"}},
		{"over, another room named", func(t *testing.T, b *sweepBench) {
			b.recording(t, ended, namedRoom("room"))
			b.origin("room", sweepRecID)
			b.origin("stray", sweepRecID)
		}, []string{"stray"}},

		{"in progress", func(t *testing.T, b *sweepBench) {
			b.recording(t, nil, namedRoom("room"))
			b.origin("room", sweepRecID)
		}, nil},
		{"in progress, room not named", func(t *testing.T, b *sweepBench) {
			b.recording(t, nil, nil)
			b.origin("room", sweepRecID)
		}, nil},
		{"in progress, another room named", func(t *testing.T, b *sweepBench) {
			b.recording(t, nil, namedRoom("other"))
			b.origin("room", sweepRecID)
		}, nil},
		{"over, within its days", func(t *testing.T, b *sweepBench) {
			b.recording(t, ended, namedRoom("room"))
			b.origin("room", sweepRecID)
		}, nil},
		{"over, room not named", func(t *testing.T, b *sweepBench) {
			b.recording(t, ended, nil)
			b.origin("room", sweepRecID)
		}, nil},
		{"over, a role but no room named", func(t *testing.T, b *sweepBench) {
			b.recording(t, ended, &recordingwire.MeetingRoom{Attendance: recordingwire.AttendanceNotes, State: recordingwire.RoomNone})
			b.origin("room", sweepRecID)
		}, nil},
		{"unreadable recording", func(t *testing.T, b *sweepBench) {
			b.recording(t, nil, nil)
			if err := os.WriteFile(filepath.Join(b.engine.Store.Dir, kb.KindRecording, sweepRecID, "meta.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			b.origin("room", sweepRecID)
		}, nil},
		{"not a room", func(_ *testing.T, b *sweepBench) {
			b.host.origins["followup"] = recordingwire.ConversationOrigin{Machine: "m1", Origin: c5c2OriginFollowup, Ref: sweepRecID}
		}, nil},
		{"unreadable origin records", func(t *testing.T, b *sweepBench) {
			b.recording(t, trimmed, namedRoom("room"))
			b.host.unreadable = true
		}, nil},
		{"recording not ready", func(t *testing.T, b *sweepBench) {
			b.recording(t, trimmed, namedRoom("room"))
			b.runtime.SetCandidateReady("run-1", 1, false)
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSweepBench(t)
			tc.setup(t, b)
			b.runtime.SweepRooms(t.Context(), b.engine)
			if !slices.Equal(b.host.asked, tc.want) {
				t.Fatalf("rooms deleted = %v, want %v", b.host.asked, tc.want)
			}
			if len(tc.want) == 0 {
				return
			}
			if want := meetingRoomDir + "/" + sweepRecID; b.host.dirs[0] != want {
				t.Fatalf("directory = %q, want %q", b.host.dirs[0], want)
			}
			b.runtime.SweepRooms(t.Context(), b.engine) // forgotten: the next pass has nothing to ask
			if !slices.Equal(b.host.asked, tc.want) {
				t.Fatalf("after another pass = %v, want %v", b.host.asked, tc.want)
			}
		})
	}
}

// An offline computer is asked again at the next pass, and the room is shown as ended until then.
func TestSweepRoomsAsksAnOfflineComputerAgain(t *testing.T) {
	b := newSweepBench(t)
	b.recording(t, trimmed, namedRoom("room"))
	b.origin("room", sweepRecID)
	state := func() recordingwire.MeetingRoom {
		m, _, err := b.engine.MeetingRead(sweepRecID)
		if err != nil || m.Room == nil {
			t.Fatalf("meeting = %+v, %v", m, err)
		}
		return *m.Room
	}
	b.host.offline = true
	b.runtime.SweepRooms(t.Context(), b.engine)
	if rm := state(); rm.State != recordingwire.RoomEnded || rm.SessionID != "room" || len(b.host.origins) != 1 || len(b.host.guests) != 0 {
		t.Fatalf("after a failed delete: room %+v, origins %v, guests dropped %v", rm, b.host.origins, b.host.guests)
	}
	b.host.offline = false
	b.runtime.SweepRooms(t.Context(), b.engine)
	if rm := state(); rm.State != recordingwire.RoomDeleted || rm.SessionID != "" || len(b.host.origins) != 0 {
		t.Fatalf("after the delete: room %+v, origins %v", rm, b.host.origins)
	}
	if want := []string{"room", MeetingRoomSessionID(sweepRecID)}; !slices.Equal(b.host.guests, want) {
		t.Fatalf("guests dropped = %v, want %v", b.host.guests, want)
	}
}
