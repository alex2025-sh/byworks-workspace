// Package giftrequest is the reference implementation of the Request Gift
// plugin's deterministic core: the GiftRequest state machine, eligibility
// checks, submission guard and the tools exposed to the agent.
//
// The agent never decides eligibility and never submits. It can only read
// prefill context, preview eligibility and save drafts (see tools.go).
package giftrequest

import (
	"errors"
	"time"
)

// State is the lifecycle state of a GiftRequest.
type State string

const (
	StateDraft                  State = "DRAFT"
	StatePendingApproval        State = "PENDING_APPROVAL"
	StateITSMCreateFailed       State = "ITSM_CREATE_FAILED"
	StateReturned               State = "RETURNED"
	StateRejected               State = "REJECTED"
	StateDispatching            State = "DISPATCHING"
	StateDispatchPending        State = "DISPATCH_PENDING"
	StateDispatchPendingTimeout State = "DISPATCH_PENDING_TIMEOUT"
	StateSuccess                State = "SUCCESS"
	StateFailed                 State = "FAILED"
)

var transitions = map[State][]State{
	StateDraft:                  {StatePendingApproval, StateITSMCreateFailed, StateDispatching, StateFailed},
	StatePendingApproval:        {StateDispatching, StateRejected, StateReturned, StateFailed},
	StateITSMCreateFailed:       {StatePendingApproval, StateITSMCreateFailed},
	StateReturned:               {StatePendingApproval, StateITSMCreateFailed},
	StateDispatching:            {StateSuccess, StateDispatchPending, StateFailed},
	StateDispatchPending:        {StateSuccess, StateDispatchPending, StateFailed, StateDispatchPendingTimeout},
	StateDispatchPendingTimeout: {StateSuccess, StateFailed},
}

// CanTransitionTo reports whether s -> t is a legal transition.
func (s State) CanTransitionTo(t State) bool {
	for _, n := range transitions[s] {
		if n == t {
			return true
		}
	}
	return false
}

// Terminal reports whether no further transitions are possible.
func (s State) Terminal() bool {
	return s == StateRejected || s == StateSuccess || s == StateFailed
}

// Open reports whether the request still blocks a new request on the same task.
func (s State) Open() bool { return !s.Terminal() }

// FieldSource says who produced a field value.
type FieldSource string

const (
	SourceSystem FieldSource = "system"
	SourceAI     FieldSource = "ai"
	SourceRM     FieldSource = "rm"
)

// Provenance records where a field value came from and whether the RM changed
// an AI suggestion. It is the basis for audit and for the "field edit rate"
// metric used to evaluate the skill.
type Provenance struct {
	Source       FieldSource `json:"source"`
	Evidence     string      `json:"evidence,omitempty"`
	AISuggested  any         `json:"ai_suggested,omitempty"`
	EditedByRM   bool        `json:"edited_by_rm"`
	ReviewedByRM bool        `json:"reviewed_by_rm"`
}

// GiftRequest is a sub-object of a Task. One task can have several rounds
// (after RETURNED), but at most one open request at a time.
type GiftRequest struct {
	ID              string                `json:"id"`
	TaskID          string                `json:"task_id"`
	TaskType        string                `json:"task_type"`
	UID             string                `json:"uid"`
	RMID            string                `json:"rm_id"`
	Round           int                   `json:"round"`
	State           State                 `json:"state"`
	SchemaVersion   string                `json:"schema_version"`
	Fields          map[string]any        `json:"fields"`
	Provenance      map[string]Provenance `json:"provenance"`
	Eligibility     *EligibilityResult    `json:"eligibility,omitempty"`
	ITSMTicketID    string                `json:"itsm_ticket_id,omitempty"`
	ITSMTicketURL   string                `json:"itsm_ticket_url,omitempty"`
	DispatchRef     string                `json:"dispatch_ref,omitempty"`
	DispatchPolls   int                   `json:"dispatch_polls"`
	DispatchStarted time.Time             `json:"dispatch_started,omitempty"`
	FailureReason   string                `json:"failure_reason,omitempty"`
	FailureRule     string                `json:"failure_rule,omitempty"`
	IdempotencyKeys []string              `json:"-"`
	SubmittedAt     time.Time             `json:"submitted_at,omitempty"`
	CreatedAt       time.Time             `json:"created_at"`
	UpdatedAt       time.Time             `json:"updated_at"`
	Version         int                   `json:"version"`
}

// GiftType returns the gift_type field as a string.
func (r *GiftRequest) GiftType() string {
	s, _ := r.Fields["gift_type"].(string)
	return s
}

// Actor is whoever triggers a command.
type Actor struct {
	ID          string
	Kind        string // "rm", "system", "itsm", "vipops", "agent"
	Permissions []string
}

func (a Actor) Has(p string) bool {
	for _, x := range a.Permissions {
		if x == p {
			return true
		}
	}
	return false
}

// PermRequestGift is required to submit a gift request.
const PermRequestGift = "vip.gift.request"

// Task is the subset of a Bywork Task the plugin needs.
type Task struct {
	ID         string
	Type       string
	UID        string
	AssigneeRM string
	Signal     string
	CreatedAt  time.Time
}

// HistoryEvent is appended to the original Task History for every step.
type HistoryEvent struct {
	TraceID   string         `json:"trace_id"`
	TaskID    string         `json:"task_id"`
	RequestID string         `json:"request_id,omitempty"`
	Round     int            `json:"round"`
	Action    string         `json:"action"`
	From      State          `json:"from,omitempty"`
	To        State          `json:"to,omitempty"`
	ActorID   string         `json:"actor_id"`
	ActorKind string         `json:"actor_kind"`
	Reason    string         `json:"reason,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	At        time.Time      `json:"at"`
}

var (
	ErrForbidden       = errors.New("actor is not allowed to request a gift on this task")
	ErrNotHumanGesture = errors.New("submit must come from an RM click on the form")
	ErrDuplicate       = errors.New("an open gift request already exists for this task")
	ErrInvalidState    = errors.New("operation not allowed in current state")
	ErrNotFound        = errors.New("not found")
	ErrValidation      = errors.New("form validation failed")
	// ErrConflict is returned by Repository.Update when the stored version no
	// longer matches (optimistic lock), e.g. two concurrent clicks on submit.
	ErrConflict = errors.New("gift request was modified concurrently")
)
