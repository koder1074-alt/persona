package assistantwire

import "errors"

// Direct task/to-do cancellation and close-guard wire contracts (#39867). Routes live in this domain file so the
// frozen Routes literal in bus.go takes no new name.
const (
	RouteTodoCancel = "POST /api/v1/todos/{id}/cancel"
	RouteTaskCancel = "POST /api/v1/tasks/{id}/cancel"
)

func init() {
	Routes = appendRoutesUnique(Routes, RouteTodoCancel, RouteTaskCancel)
	TaskWriteRoutes = appendRoutesUnique(TaskWriteRoutes, RouteTaskCancel)
}

// TodoCloseBlockerKind names why an open to-do holds an active commitment opposing closure.
type TodoCloseBlockerKind string

const (
	TodoCloseBlockerActiveAgent  TodoCloseBlockerKind = "active_agent"
	TodoCloseBlockerExternalWait TodoCloseBlockerKind = "external_wait"
	TodoCloseBlockerOpenPR       TodoCloseBlockerKind = "open_pr"
	TodoCloseBlockerExternalRun  TodoCloseBlockerKind = "external_run"
	TodoCloseBlockerActiveWatch  TodoCloseBlockerKind = "active_watch"
)

// TodoCloseBlockerKinds are every known blocker kind, in canonical order.
var TodoCloseBlockerKinds = []TodoCloseBlockerKind{
	TodoCloseBlockerActiveAgent,
	TodoCloseBlockerExternalWait,
	TodoCloseBlockerOpenPR,
	TodoCloseBlockerExternalRun,
	TodoCloseBlockerActiveWatch,
}

// Valid reports whether k is one of TodoCloseBlockerKinds.
func (k TodoCloseBlockerKind) Valid() bool {
	switch k {
	case TodoCloseBlockerActiveAgent, TodoCloseBlockerExternalWait, TodoCloseBlockerOpenPR, TodoCloseBlockerExternalRun, TodoCloseBlockerActiveWatch:
		return true
	}
	return false
}

// TodoCloseBlocker describes one active commitment opposing task closure.
type TodoCloseBlocker struct {
	Kind    TodoCloseBlockerKind `json:"kind"`
	Summary string               `json:"summary"`
	Ref     string               `json:"ref,omitempty"`
}

// TodoCancelRequest is the JSON body of POST /api/v1/todos/{id}/cancel and POST /api/v1/tasks/{id}/cancel.
type TodoCancelRequest struct {
	Reason                string          `json:"reason,omitempty"`
	ExpectedVersion       *int64          `json:"expected_version,omitempty"`
	OwnerCancelDecisionID OwnerDecisionID `json:"owner_cancel_decision_id,omitempty"`
}

// TodoVersionConflictReply is the 409 response body when expected_version does not match the stored state_revision.
type TodoVersionConflictReply struct {
	Message        string `json:"error"`
	Code           string `json:"code"`
	CurrentVersion int64  `json:"current_version"`
}

// TodoCloseBlockedReply is the 409 response body when CloseGuard blocks closing a task with active commitments.
type TodoCloseBlockedReply struct {
	Message  string             `json:"error"`
	Code     string             `json:"code"`
	Blockers []TodoCloseBlocker `json:"blockers"`
}

// TodoCloseForceAck is the validated force-close acknowledgement passed from closeguardadapt to application handlers.
type TodoCloseForceAck struct {
	Reason   string
	Blockers []TodoCloseBlocker
}

// Validation errors shared by the cancel and close-guard boundaries.
var (
	ErrTodoCancelReasonTooLong = errors.New("cancel reason must be at most 500 characters")
	ErrForceReasonRequired     = errors.New("force close requires a non-empty force_reason")
	ErrForceReasonWithoutForce = errors.New("force_reason requires force=true")
	ErrForceReasonTooLong      = errors.New("force_reason must be at most 500 characters")
)
