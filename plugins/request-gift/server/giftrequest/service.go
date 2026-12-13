package giftrequest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"
)

type Config struct {
	ITSMCreateRetries        int
	ApprovalChain            []string
	DispatchPendingMaxPolls  int
	DispatchPendingTimeout   time.Duration
	RevalidateBeforeDispatch bool
}

func DefaultConfig() Config {
	return Config{
		ITSMCreateRetries:        3,
		ApprovalChain:            []string{"COUNTRY_MANAGER", "COE"},
		DispatchPendingMaxPolls:  48,
		DispatchPendingTimeout:   72 * time.Hour,
		RevalidateBeforeDispatch: true,
	}
}

type Service struct {
	Cfg         Config
	Repo        Repository
	Tasks       TaskStore
	Schemas     FormSchemas
	Eligibility Eligibility
	ITSM        ITSM
	VIPOps      VIPOps
	Clock       Clock
	IDs         IDGen
}

// ---------- commands ----------

// SubmitCommand comes only from the right-panel form (surface action "submit").
type SubmitCommand struct {
	TaskID         string
	Actor          Actor
	Gesture        string // must be "click"; set by the UI shell, not by the agent
	IdempotencyKey string // one per click session; repeated clicks reuse it
	TraceID        string
	Fields         map[string]any
}

type ResubmitCommand struct {
	RequestID      string
	Actor          Actor
	Gesture        string
	IdempotencyKey string
	TraceID        string
	Fields         map[string]any
}

// DraftCommand is used by the agent tool save_draft (Source=ai) and by RM
// edits in the form before submit (Source=rm).
type DraftCommand struct {
	TaskID   string
	Actor    Actor // agent acts on behalf of the RM: Actor.ID is the RM's ID
	Source   FieldSource
	Fields   map[string]any
	Evidence map[string]string
	TraceID  string
}

// ---------- draft ----------

func (s *Service) SaveDraft(ctx context.Context, cmd DraftCommand) (*GiftRequest, error) {
	task, err := s.Tasks.Get(ctx, cmd.TaskID)
	if err != nil {
		return nil, err
	}
	if task.AssigneeRM != cmd.Actor.ID {
		return nil, ErrForbidden
	}
	schema, err := s.Schemas.Current(ctx)
	if err != nil {
		return nil, err
	}
	if err := schema.Validate(cmd.Fields, true); err != nil {
		return nil, err
	}
	if err := rejectReadOnly(schema, cmd.Fields); err != nil {
		return nil, err
	}

	r, err := s.Repo.FindOpenByTask(ctx, task.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := s.Clock.Now()
	if r == nil {
		r = &GiftRequest{
			ID: s.IDs.New(), TaskID: task.ID, TaskType: task.Type, UID: task.UID, RMID: task.AssigneeRM,
			Round: 1, State: StateDraft, SchemaVersion: schema.Version,
			Fields:     map[string]any{"uid": task.UID},
			Provenance: map[string]Provenance{"uid": {Source: SourceSystem, Evidence: "Task " + task.ID}},
			CreatedAt:  now, UpdatedAt: now,
		}
		if err := s.Repo.Create(ctx, r); err != nil {
			return nil, err
		}
	} else if r.State != StateDraft && r.State != StateReturned {
		return nil, fmt.Errorf("%w: request is %s", ErrInvalidState, r.State)
	}

	for k, v := range cmd.Fields {
		prev := r.Provenance[k]
		p := Provenance{Source: cmd.Source, Evidence: cmd.Evidence[k]}
		switch cmd.Source {
		case SourceAI:
			p.AISuggested = v
		case SourceRM:
			p.AISuggested = prev.AISuggested
			p.EditedByRM = prev.AISuggested != nil && !reflect.DeepEqual(prev.AISuggested, v)
			p.ReviewedByRM = true
			if p.Evidence == "" {
				p.Evidence = prev.Evidence
			}
		}
		r.Fields[k] = v
		r.Provenance[k] = p
	}
	r.UpdatedAt = now
	if err := s.Repo.Update(ctx, r); err != nil {
		return nil, err
	}
	s.history(ctx, cmd.TraceID, r, "draft_saved", "", "", cmd.Actor, "", map[string]any{"source": cmd.Source, "fields": keys(cmd.Fields)})
	return r, nil
}

// ---------- submit ----------

func (s *Service) Submit(ctx context.Context, cmd SubmitCommand) (*GiftRequest, error) {
	if cmd.Gesture != "click" || cmd.Actor.Kind != "rm" {
		return nil, ErrNotHumanGesture
	}
	if r, err := s.Repo.FindByIdempotencyKey(ctx, cmd.IdempotencyKey); err == nil && r != nil {
		return r, nil // repeated click / network retry
	}

	task, err := s.Tasks.Get(ctx, cmd.TaskID)
	if err != nil {
		return nil, err
	}
	// Guard: has permission, form valid, not duplicate. Failures block and are recorded.
	if !cmd.Actor.Has(PermRequestGift) || task.AssigneeRM != cmd.Actor.ID {
		s.blocked(ctx, cmd.TraceID, task, cmd.Actor, ErrForbidden.Error())
		return nil, ErrForbidden
	}
	schema, err := s.Schemas.Current(ctx)
	if err != nil {
		return nil, err
	}
	if err := schema.Validate(cmd.Fields, false); err != nil {
		s.blocked(ctx, cmd.TraceID, task, cmd.Actor, err.Error())
		return nil, err
	}
	if cmd.Fields["uid"] != task.UID {
		err := &ValidationError{[]FieldError{{"uid", "does not match task VIP"}}}
		s.blocked(ctx, cmd.TraceID, task, cmd.Actor, err.Error())
		return nil, err
	}

	r, err := s.Repo.FindOpenByTask(ctx, task.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if r != nil && r.State != StateDraft {
		s.blocked(ctx, cmd.TraceID, task, cmd.Actor, ErrDuplicate.Error())
		return nil, ErrDuplicate
	}
	now := s.Clock.Now()
	if r == nil {
		r = &GiftRequest{
			ID: s.IDs.New(), TaskID: task.ID, TaskType: task.Type, UID: task.UID, RMID: task.AssigneeRM,
			Round: 1, State: StateDraft, Fields: map[string]any{}, Provenance: map[string]Provenance{},
			CreatedAt: now, UpdatedAt: now,
		}
		if err := s.Repo.Create(ctx, r); err != nil {
			return nil, err
		}
	}

	s.applySubmittedFields(r, cmd.Fields)
	r.SchemaVersion = schema.Version
	r.SubmittedAt = now
	r.IdempotencyKeys = append(r.IdempotencyKeys, cmd.IdempotencyKey)
	// Claim the submission before any external call: a concurrent click on the
	// same draft loses the optimistic lock here (ErrConflict) instead of
	// creating a second ITSM ticket or a second dispatch.
	if err := s.save(ctx, r); err != nil {
		return nil, err
	}
	s.history(ctx, cmd.TraceID, r, "submitted", r.State, r.State, cmd.Actor, "", map[string]any{"provenance": r.Provenance})

	elig := s.Eligibility.Evaluate(ctx, r.UID, r.GiftType(), now)
	r.Eligibility = &elig
	s.history(ctx, cmd.TraceID, r, "eligibility_evaluated", "", "", sys(), "", map[string]any{"result": elig})

	if r.Round == 1 && elig.AllPassed {
		return r, s.dispatch(ctx, cmd.TraceID, r, "first valid submission, all three conditions passed")
	}
	return r, s.createTicket(ctx, cmd.TraceID, r)
}

// Resubmit handles RETURNED (new round, always ITSM) and ITSM_CREATE_FAILED
// (retry ticket creation for the same round).
func (s *Service) Resubmit(ctx context.Context, cmd ResubmitCommand) (*GiftRequest, error) {
	if cmd.Gesture != "click" || cmd.Actor.Kind != "rm" {
		return nil, ErrNotHumanGesture
	}
	if r, err := s.Repo.FindByIdempotencyKey(ctx, cmd.IdempotencyKey); err == nil && r != nil {
		return r, nil
	}
	r, err := s.Repo.Get(ctx, cmd.RequestID)
	if err != nil {
		return nil, err
	}
	if r.State != StateReturned && r.State != StateITSMCreateFailed {
		return nil, fmt.Errorf("%w: request is %s", ErrInvalidState, r.State)
	}
	task, err := s.Tasks.Get(ctx, r.TaskID)
	if err != nil {
		return nil, err
	}
	// Permission or form validation failure: stays where it is (back to Returned).
	if !cmd.Actor.Has(PermRequestGift) || task.AssigneeRM != cmd.Actor.ID {
		s.history(ctx, cmd.TraceID, r, "resubmit_blocked", r.State, r.State, cmd.Actor, ErrForbidden.Error(), nil)
		return r, ErrForbidden
	}
	schema, err := s.Schemas.Current(ctx)
	if err != nil {
		return nil, err
	}
	if err := schema.Validate(cmd.Fields, false); err != nil {
		s.history(ctx, cmd.TraceID, r, "resubmit_blocked", r.State, r.State, cmd.Actor, err.Error(), nil)
		return r, err
	}

	now := s.Clock.Now()
	if r.State == StateReturned {
		r.Round++ // same request, new round
	}
	s.applySubmittedFields(r, cmd.Fields)
	r.SchemaVersion = schema.Version
	r.SubmittedAt = now
	r.FailureReason = ""
	r.ITSMTicketID, r.ITSMTicketURL = "", ""
	r.IdempotencyKeys = append(r.IdempotencyKeys, cmd.IdempotencyKey)
	if err := s.save(ctx, r); err != nil { // claim, see Submit
		return nil, err
	}
	s.history(ctx, cmd.TraceID, r, "resubmitted", r.State, r.State, cmd.Actor, "", map[string]any{"round": r.Round})

	// Re-evaluate so approvers see current evidence; routing is always ITSM.
	elig := s.Eligibility.Evaluate(ctx, r.UID, r.GiftType(), now)
	r.Eligibility = &elig
	return r, s.createTicket(ctx, cmd.TraceID, r)
}

// ---------- ITSM ----------

func (s *Service) createTicket(ctx context.Context, trace string, r *GiftRequest) error {
	var lastErr error
	for i := 0; i <= s.Cfg.ITSMCreateRetries; i++ {
		t, err := s.ITSM.CreateTicket(ctx, r, s.Cfg.ApprovalChain)
		if err == nil {
			r.ITSMTicketID, r.ITSMTicketURL = t.ID, t.URL
			return s.move(ctx, trace, r, StatePendingApproval, sys(), "itsm_ticket_created", "",
				map[string]any{"ticket_id": t.ID, "ticket_url": t.URL, "chain": s.Cfg.ApprovalChain, "attempts": i + 1})
		}
		lastErr = err
	}
	r.FailureReason = "ITSM ticket creation failed: " + lastErr.Error()
	return s.move(ctx, trace, r, StateITSMCreateFailed, sys(), "itsm_create_failed", r.FailureReason, nil)
}

type ITSMDecision string

const (
	DecisionApproved ITSMDecision = "APPROVED" // both levels approved in this round
	DecisionRejected ITSMDecision = "REJECTED" // rejected at any level
	DecisionReturned ITSMDecision = "RETURNED" // returned at any level
)

// OnITSMDecision is called from the ITSM callback (or the polling fallback).
func (s *Service) OnITSMDecision(ctx context.Context, trace, ticketID string, d ITSMDecision, level, reason string) error {
	r, err := s.Repo.FindByTicket(ctx, ticketID)
	if err != nil {
		return err
	}
	if r.State != StatePendingApproval {
		return fmt.Errorf("%w: ticket %s decision %s but request is %s", ErrInvalidState, ticketID, d, r.State)
	}
	actor := Actor{ID: "itsm:" + level, Kind: "itsm"}
	data := map[string]any{"ticket_id": ticketID, "level": level}
	switch d {
	case DecisionApproved:
		s.history(ctx, trace, r, "itsm_approved", "", "", actor, reason, data)
		return s.dispatch(ctx, trace, r, "approved by "+fmt.Sprint(s.Cfg.ApprovalChain))
	case DecisionRejected:
		r.FailureReason = reason
		return s.move(ctx, trace, r, StateRejected, actor, "itsm_rejected", reason, data)
	case DecisionReturned:
		r.FailureReason = reason
		return s.move(ctx, trace, r, StateReturned, actor, "itsm_returned", reason, data)
	}
	return fmt.Errorf("unknown ITSM decision %q", d)
}

// ---------- VIP OPS dispatch ----------

func (s *Service) dispatchKey(r *GiftRequest) string { return fmt.Sprintf("%s:%d", r.ID, r.Round) }

func (s *Service) dispatch(ctx context.Context, trace string, r *GiftRequest, why string) error {
	if s.Cfg.RevalidateBeforeDispatch {
		if dup, at, err := s.receivedSameTypeSince(ctx, r); err != nil {
			// Cannot confirm: do not dispatch blindly.
			r.FailureReason = "pre-dispatch duplicate check unavailable: " + err.Error()
			return s.move(ctx, trace, r, StateFailed, sys(), "predispatch_check_failed", r.FailureReason, nil)
		} else if dup {
			r.FailureReason = fmt.Sprintf("same-type gift dispatched on %s after submission", at.Format("2006-01-02"))
			r.FailureRule = CheckNoRepeat
			return s.move(ctx, trace, r, StateFailed, sys(), "predispatch_duplicate", r.FailureReason, nil)
		}
	}

	r.DispatchStarted = s.Clock.Now()
	r.DispatchPolls = 0
	if err := s.move(ctx, trace, r, StateDispatching, sys(), "dispatch_triggered", why, map[string]any{"idempotency_key": s.dispatchKey(r)}); err != nil {
		return err
	}
	res, err := s.VIPOps.Dispatch(ctx, r, s.dispatchKey(r))
	if err != nil {
		// The call may or may not have reached VIP OPS: treat as pending and poll
		// with the same idempotency key instead of failing or re-sending.
		res = DispatchResult{Status: DispatchPending, Reason: "dispatch result unknown: " + err.Error()}
	}
	return s.applyDispatch(ctx, trace, r, res)
}

// PollDispatch is run by the scheduler (XXL-Job heartbeat) for DISPATCH_PENDING requests.
func (s *Service) PollDispatch(ctx context.Context, trace, requestID string) error {
	r, err := s.Repo.Get(ctx, requestID)
	if err != nil {
		return err
	}
	if r.State != StateDispatching && r.State != StateDispatchPending {
		return nil
	}
	res, err := s.VIPOps.GetDispatchResult(ctx, r.UID, s.dispatchKey(r))
	if err != nil {
		res = DispatchResult{Status: DispatchPending, Reason: "query failed: " + err.Error()}
	}
	return s.applyDispatch(ctx, trace, r, res)
}

// PollStats summarises one PollPending run.
type PollStats struct {
	Scanned int      `json:"scanned"`
	Failed  int      `json:"failed"`
	Errors  []string `json:"errors,omitempty"`
}

// PollPending is the XXL-Job heartbeat entry: it polls VIP OPS for up to limit
// requests still waiting on a dispatch result, oldest first. One request's
// error does not stop the batch.
func (s *Service) PollPending(ctx context.Context, trace string, limit int) (PollStats, error) {
	rs, err := s.Repo.ListByStates(ctx, []State{StateDispatching, StateDispatchPending}, limit)
	if err != nil {
		return PollStats{}, err
	}
	var st PollStats
	for _, r := range rs {
		st.Scanned++
		if err := s.PollDispatch(ctx, trace, r.ID); err != nil {
			st.Failed++
			st.Errors = append(st.Errors, r.ID+": "+err.Error())
		}
	}
	return st, nil
}

// OnDispatchResult is the VIP OPS callback. It can also resolve a timed-out request.
func (s *Service) OnDispatchResult(ctx context.Context, trace, requestID string, res DispatchResult) error {
	r, err := s.Repo.Get(ctx, requestID)
	if err != nil {
		return err
	}
	switch r.State {
	case StateDispatching, StateDispatchPending, StateDispatchPendingTimeout:
		return s.applyDispatch(ctx, trace, r, res)
	case StateSuccess, StateFailed:
		return nil // duplicate callback
	}
	return fmt.Errorf("%w: dispatch result for request in %s", ErrInvalidState, r.State)
}

func (s *Service) applyDispatch(ctx context.Context, trace string, r *GiftRequest, res DispatchResult) error {
	actor := Actor{ID: "vipops", Kind: "vipops"}
	data := map[string]any{"status": res.Status, "ref": res.Ref, "reason": res.Reason, "rule": res.Rule}
	switch res.Status {
	case DispatchSuccess:
		r.DispatchRef, r.FailureReason = res.Ref, ""
		return s.move(ctx, trace, r, StateSuccess, actor, "dispatch_success", "", data)
	case DispatchFailed:
		r.FailureReason, r.FailureRule = res.Reason, res.Rule
		return s.move(ctx, trace, r, StateFailed, actor, "dispatch_failed", res.Reason, data)
	case DispatchPending:
		r.DispatchPolls++
		r.FailureReason = res.Reason
		if r.State == StateDispatchPendingTimeout {
			return s.save(ctx, r)
		}
		elapsed := s.Clock.Now().Sub(r.DispatchStarted)
		if r.DispatchPolls > s.Cfg.DispatchPendingMaxPolls || elapsed > s.Cfg.DispatchPendingTimeout {
			return s.move(ctx, trace, r, StateDispatchPendingTimeout, sys(), "dispatch_pending_timeout",
				fmt.Sprintf("no final result after %d polls / %s", r.DispatchPolls, elapsed.Round(time.Minute)), data)
		}
		if r.State == StateDispatchPending {
			return s.save(ctx, r) // keep pending; don't flood history with every poll
		}
		return s.move(ctx, trace, r, StateDispatchPending, actor, "dispatch_pending", res.Reason, data)
	}
	return fmt.Errorf("unknown dispatch status %q", res.Status)
}

func (s *Service) receivedSameTypeSince(ctx context.Context, r *GiftRequest) (bool, time.Time, error) {
	recs, err := s.Eligibility.History.List(ctx, r.UID, r.SubmittedAt)
	if err != nil {
		return false, time.Time{}, err
	}
	for _, g := range recs {
		if g.GiftType == r.GiftType() && !g.ReceivedAt.Before(r.SubmittedAt) {
			return true, g.ReceivedAt, nil
		}
	}
	return false, time.Time{}, nil
}

// ---------- helpers ----------

// applySubmittedFields merges the submitted values and derives provenance on
// the server, rather than trusting what the client claims.
func (s *Service) applySubmittedFields(r *GiftRequest, fields map[string]any) {
	for k, v := range fields {
		prev, had := r.Provenance[k]
		p := prev
		if !had {
			p = Provenance{Source: SourceRM}
		}
		if prev.Source == SourceAI || prev.AISuggested != nil {
			p.EditedByRM = !reflect.DeepEqual(prev.AISuggested, v)
			if p.EditedByRM {
				p.Source = SourceRM
			}
		} else if prev.Source == SourceSystem && !reflect.DeepEqual(r.Fields[k], v) {
			p.Source, p.EditedByRM = SourceRM, true
		}
		p.ReviewedByRM = true
		r.Fields[k] = v
		r.Provenance[k] = p
	}
}

func (s *Service) move(ctx context.Context, trace string, r *GiftRequest, to State, actor Actor, action, reason string, data map[string]any) error {
	from := r.State
	if !from.CanTransitionTo(to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidState, from, to)
	}
	r.State = to
	if err := s.save(ctx, r); err != nil {
		r.State = from
		return err
	}
	s.history(ctx, trace, r, action, from, to, actor, reason, data)
	return nil
}

func (s *Service) save(ctx context.Context, r *GiftRequest) error {
	r.UpdatedAt = s.Clock.Now()
	return s.Repo.Update(ctx, r)
}

func (s *Service) history(ctx context.Context, trace string, r *GiftRequest, action string, from, to State, a Actor, reason string, data map[string]any) {
	_ = s.Tasks.AppendHistory(ctx, HistoryEvent{
		TraceID: trace, TaskID: r.TaskID, RequestID: r.ID, Round: r.Round, Action: action,
		From: from, To: to, ActorID: a.ID, ActorKind: a.Kind, Reason: reason, Data: data, At: s.Clock.Now(),
	})
}

func (s *Service) blocked(ctx context.Context, trace string, t Task, a Actor, reason string) {
	_ = s.Tasks.AppendHistory(ctx, HistoryEvent{
		TraceID: trace, TaskID: t.ID, Action: "submit_blocked", ActorID: a.ID, ActorKind: a.Kind, Reason: reason, At: s.Clock.Now(),
	})
}

func rejectReadOnly(schema FormSchema, fields map[string]any) error {
	var errs []FieldError
	for _, f := range schema.Fields {
		if _, ok := fields[f.Key]; ok && f.ReadOnly {
			errs = append(errs, FieldError{f.Key, "read-only, set by system"})
		}
	}
	if len(errs) > 0 {
		return &ValidationError{errs}
	}
	return nil
}

func sys() Actor { return Actor{ID: "system", Kind: "system"} }

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
