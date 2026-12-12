package giftrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeITSM struct {
	failTimes int
	calls     int
	created   []string
}

func (f *fakeITSM) CreateTicket(_ context.Context, r *GiftRequest, _ []string) (ITSMTicket, error) {
	f.calls++
	if f.calls <= f.failTimes {
		return ITSMTicket{}, errors.New("itsm 503")
	}
	id := fmt.Sprintf("ITSM-%d", f.calls)
	f.created = append(f.created, id)
	return ITSMTicket{ID: id, URL: "https://itsm.example/" + id}, nil
}

type fakeVIPOps struct {
	next      []DispatchResult
	dispatchE error
	keys      []string
}

func (f *fakeVIPOps) pop() DispatchResult {
	if len(f.next) == 0 {
		return DispatchResult{Status: DispatchSuccess, Ref: "R-1"}
	}
	r := f.next[0]
	f.next = f.next[1:]
	return r
}

func (f *fakeVIPOps) Dispatch(_ context.Context, _ *GiftRequest, key string) (DispatchResult, error) {
	f.keys = append(f.keys, key)
	if f.dispatchE != nil {
		return DispatchResult{}, f.dispatchE
	}
	return f.pop(), nil
}

func (f *fakeVIPOps) GetDispatchResult(context.Context, string, string) (DispatchResult, error) {
	return f.pop(), nil
}

type env struct {
	svc   *Service
	tasks *MemTasks
	hist  *MemGiftHistory
	itsm  *fakeITSM
	ops   *fakeVIPOps
	clock *FixedClock
	tools Tools
}

var now = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

func f64(v float64) *float64 { return &v }

func testSchema() FormSchema {
	return FormSchema{Version: "dev-1", Fields: []FieldDef{
		{Key: "uid", Type: "string", Required: true, ReadOnly: true},
		{Key: "gift_type", Type: "enum", Required: true, Options: []string{"BIRTHDAY", "RETENTION", "CUSTOM"}},
		{Key: "gift_item", Type: "string", Required: true},
		{Key: "amount_usd", Type: "number", Required: true, Min: f64(1), Max: f64(5000)},
		{Key: "recipient_name", Type: "string", Required: true, MaxLen: 100},
		{Key: "delivery_contact", Type: "string", Required: true, Sensitive: true},
		{Key: "reason", Type: "text", Required: true, MaxLen: 500},
		{Key: "expected_date", Type: "date"},
	}}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		tasks: &MemTasks{Tasks: map[string]Task{
			"T1": {ID: "T1", Type: "VIP_BIRTHDAY", UID: "U1", AssigneeRM: "rm-amy", Signal: "birthday_in_14d", CreatedAt: now},
			"T2": {ID: "T2", Type: "VIP_CHURN_RISK", UID: "U2", AssigneeRM: "rm-amy", CreatedAt: now},
		}},
		hist:  &MemGiftHistory{},
		itsm:  &fakeITSM{},
		ops:   &fakeVIPOps{},
		clock: &FixedClock{T: now},
	}
	profiles := MemProfiles{
		"U1": {UID: "U1", Name: "Alice Wong", Tier: 5, Source: "Organic"},
		"U2": {UID: "U2", Name: "Bob Li", Tier: 3, Source: "Custom"},
	}
	e.svc = &Service{
		Cfg: DefaultConfig(), Repo: NewMemRepo(), Tasks: e.tasks, Schemas: StaticSchema(testSchema()),
		Eligibility: Eligibility{Profiles: profiles, History: e.hist, Config: MemThresholds{"BIRTHDAY": 4, "RETENTION": 3, "CUSTOM": 6}},
		ITSM:        e.itsm, VIPOps: e.ops, Clock: e.clock, IDs: &SeqIDs{},
	}
	e.tools = Tools{Svc: e.svc, Profiles: profiles}
	return e
}

var amy = Actor{ID: "rm-amy", Kind: "rm", Permissions: []string{PermRequestGift}}

func fields(uid, giftType string) map[string]any {
	return map[string]any{
		"uid": uid, "gift_type": giftType, "gift_item": "Wine Set", "amount_usd": 200.0,
		"recipient_name": "Alice Wong", "delivery_contact": "+852 ****", "reason": "Birthday gift",
	}
}

func submit(e *env, task, uid, gt, key string) (*GiftRequest, error) {
	return e.svc.Submit(context.Background(), SubmitCommand{TaskID: task, Actor: amy, Gesture: "click", IdempotencyKey: key, TraceID: "tr", Fields: fields(uid, gt)})
}

func mustState(t *testing.T, e *env, id string, want State) *GiftRequest {
	t.Helper()
	r, err := e.svc.Repo.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != want {
		t.Fatalf("state = %s, want %s (reason=%q)", r.State, want, r.FailureReason)
	}
	return r
}

func TestFirstSubmissionAllPassedDispatchesDirectly(t *testing.T) {
	e := newEnv(t)
	r, err := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	if err != nil {
		t.Fatal(err)
	}
	got := mustState(t, e, r.ID, StateSuccess)
	if e.itsm.calls != 0 {
		t.Fatalf("ITSM should not be called, got %d", e.itsm.calls)
	}
	if got.DispatchRef != "R-1" || e.ops.keys[0] != r.ID+":1" {
		t.Fatalf("unexpected dispatch: ref=%s keys=%v", got.DispatchRef, e.ops.keys)
	}
}

func TestAnyCheckFailsGoesToITSMThenApproved(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -3, 0)})
	r, err := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	if err != nil {
		t.Fatal(err)
	}
	got := mustState(t, e, r.ID, StatePendingApproval)
	if got.ITSMTicketURL == "" {
		t.Fatal("ticket url should be saved for View ITSM ticket")
	}
	if got.Eligibility.Checks[2].Status != CheckFail {
		t.Fatalf("repeat check = %s", got.Eligibility.Checks[2].Status)
	}
	if err := e.svc.OnITSMDecision(context.Background(), "tr", got.ITSMTicketID, DecisionApproved, "COE", ""); err != nil {
		t.Fatal(err)
	}
	mustState(t, e, r.ID, StateSuccess)
}

func TestUnknownCheckCountsAsNotPassed(t *testing.T) {
	e := newEnv(t)
	e.hist.Err = errors.New("bydata timeout")
	r, err := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	if err != nil {
		t.Fatal(err)
	}
	got := mustState(t, e, r.ID, StatePendingApproval)
	if got.Eligibility.Checks[2].Status != CheckUnknown {
		t.Fatalf("want UNKNOWN, got %s", got.Eligibility.Checks[2].Status)
	}
}

func TestCustomSourceAndLowTierGoToITSM(t *testing.T) {
	e := newEnv(t)
	f := fields("U2", "RETENTION")
	f["recipient_name"] = "Bob Li"
	r, err := e.svc.Submit(context.Background(), SubmitCommand{TaskID: "T2", Actor: amy, Gesture: "click", IdempotencyKey: "k", Fields: f})
	if err != nil {
		t.Fatal(err)
	}
	got := mustState(t, e, r.ID, StatePendingApproval)
	if got.Eligibility.Checks[1].Status != CheckFail {
		t.Fatalf("source check = %s", got.Eligibility.Checks[1].Status)
	}
}

func TestRejected(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -1, 0)})
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	r = mustState(t, e, r.ID, StatePendingApproval)
	if err := e.svc.OnITSMDecision(context.Background(), "tr", r.ITSMTicketID, DecisionRejected, "COUNTRY_MANAGER", "budget exceeded"); err != nil {
		t.Fatal(err)
	}
	got := mustState(t, e, r.ID, StateRejected)
	if got.FailureReason != "budget exceeded" {
		t.Fatal("rejection reason should be kept")
	}
	// Terminal: task can start a fresh request afterwards.
	if _, err := submit(e, "T1", "U1", "BIRTHDAY", "k2"); err != nil {
		t.Fatalf("new request after rejection: %v", err)
	}
}

func TestReturnedResubmitAlwaysGoesToITSMEvenIfEligible(t *testing.T) {
	e := newEnv(t)
	e.hist.Err = errors.New("temporarily down") // first round: UNKNOWN -> ITSM
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	r = mustState(t, e, r.ID, StatePendingApproval)
	if err := e.svc.OnITSMDecision(context.Background(), "tr", r.ITSMTicketID, DecisionReturned, "COE", "fix amount"); err != nil {
		t.Fatal(err)
	}
	mustState(t, e, r.ID, StateReturned)

	e.hist.Err = nil // now all three would pass
	f := fields("U1", "BIRTHDAY")
	f["amount_usd"] = 150.0
	got, err := e.svc.Resubmit(context.Background(), ResubmitCommand{RequestID: r.ID, Actor: amy, Gesture: "click", IdempotencyKey: "k2", Fields: f})
	if err != nil {
		t.Fatal(err)
	}
	got = mustState(t, e, got.ID, StatePendingApproval)
	if got.Round != 2 || !got.Eligibility.AllPassed {
		t.Fatalf("round=%d allPassed=%v", got.Round, got.Eligibility.AllPassed)
	}
	if err := e.svc.OnITSMDecision(context.Background(), "tr", got.ITSMTicketID, DecisionApproved, "COE", ""); err != nil {
		t.Fatal(err)
	}
	mustState(t, e, r.ID, StateSuccess)
	if e.ops.keys[0] != r.ID+":2" {
		t.Fatalf("dispatch key should carry round 2, got %v", e.ops.keys)
	}
}

func TestResubmitValidationFailureStaysReturned(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -1, 0)})
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	r = mustState(t, e, r.ID, StatePendingApproval)
	_ = e.svc.OnITSMDecision(context.Background(), "tr", r.ITSMTicketID, DecisionReturned, "COE", "x")
	f := fields("U1", "BIRTHDAY")
	f["amount_usd"] = 99999.0
	_, err := e.svc.Resubmit(context.Background(), ResubmitCommand{RequestID: r.ID, Actor: amy, Gesture: "click", IdempotencyKey: "k2", Fields: f})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("want validation error, got %v", err)
	}
	mustState(t, e, r.ID, StateReturned)
}

func TestIdempotentDoubleClick(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -1, 0)})
	a, err := submit(e, "T1", "U1", "BIRTHDAY", "same")
	if err != nil {
		t.Fatal(err)
	}
	b, err := submit(e, "T1", "U1", "BIRTHDAY", "same")
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID || e.itsm.calls != 1 {
		t.Fatalf("double click created duplicates: %s %s itsm=%d", a.ID, b.ID, e.itsm.calls)
	}
}

func TestDuplicateOpenRequestBlocked(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -1, 0)})
	if _, err := submit(e, "T1", "U1", "BIRTHDAY", "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := submit(e, "T1", "U1", "BIRTHDAY", "k2"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("want ErrDuplicate, got %v", err)
	}
	last := e.tasks.History[len(e.tasks.History)-1]
	if last.Action != "submit_blocked" {
		t.Fatalf("block should be recorded, got %s", last.Action)
	}
}

func TestGuards(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// agent cannot submit
	_, err := e.svc.Submit(ctx, SubmitCommand{TaskID: "T1", Actor: Actor{ID: "rm-amy", Kind: "agent", Permissions: amy.Permissions}, Gesture: "click", Fields: fields("U1", "BIRTHDAY")})
	if !errors.Is(err, ErrNotHumanGesture) {
		t.Fatalf("agent submit: %v", err)
	}
	// RM without permission
	_, err = e.svc.Submit(ctx, SubmitCommand{TaskID: "T1", Actor: Actor{ID: "rm-amy", Kind: "rm"}, Gesture: "click", Fields: fields("U1", "BIRTHDAY")})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("no permission: %v", err)
	}
	// another RM's task
	_, err = e.svc.Submit(ctx, SubmitCommand{TaskID: "T1", Actor: Actor{ID: "rm-bob", Kind: "rm", Permissions: amy.Permissions}, Gesture: "click", Fields: fields("U1", "BIRTHDAY")})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("other rm: %v", err)
	}
	// missing required field
	f := fields("U1", "BIRTHDAY")
	delete(f, "reason")
	_, err = e.svc.Submit(ctx, SubmitCommand{TaskID: "T1", Actor: amy, Gesture: "click", Fields: f})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("missing reason: %v", err)
	}
	// uid tampered
	_, err = e.svc.Submit(ctx, SubmitCommand{TaskID: "T1", Actor: amy, Gesture: "click", Fields: fields("U2", "BIRTHDAY")})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("uid mismatch: %v", err)
	}
}

func TestITSMCreateRetryThenFailAndManualRetry(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -1, 0)})
	e.itsm.failTimes = 10
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	mustState(t, e, r.ID, StateITSMCreateFailed)
	if e.itsm.calls != 1+e.svc.Cfg.ITSMCreateRetries {
		t.Fatalf("calls=%d", e.itsm.calls)
	}
	e.itsm.failTimes = 0
	e.itsm.calls = 0
	got, err := e.svc.Resubmit(context.Background(), ResubmitCommand{RequestID: r.ID, Actor: amy, Gesture: "click", IdempotencyKey: "k2", Fields: fields("U1", "BIRTHDAY")})
	if err != nil {
		t.Fatal(err)
	}
	got = mustState(t, e, got.ID, StatePendingApproval)
	if got.Round != 1 {
		t.Fatalf("retry after create failure keeps the round, got %d", got.Round)
	}
}

func TestDispatchPendingThenSuccess(t *testing.T) {
	e := newEnv(t)
	e.ops.next = []DispatchResult{{Status: DispatchPending, Reason: "risk review"}, {Status: DispatchPending}, {Status: DispatchSuccess, Ref: "R-9"}}
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	mustState(t, e, r.ID, StateDispatchPending)
	ctx := context.Background()
	_ = e.svc.PollDispatch(ctx, "tr", r.ID)
	mustState(t, e, r.ID, StateDispatchPending)
	_ = e.svc.PollDispatch(ctx, "tr", r.ID)
	got := mustState(t, e, r.ID, StateSuccess)
	if got.DispatchRef != "R-9" {
		t.Fatal(got.DispatchRef)
	}
}

func TestDispatchPendingTimeout(t *testing.T) {
	e := newEnv(t)
	e.ops.next = []DispatchResult{{Status: DispatchPending}, {Status: DispatchPending}}
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	e.clock.Advance(73 * time.Hour)
	_ = e.svc.PollDispatch(context.Background(), "tr", r.ID)
	mustState(t, e, r.ID, StateDispatchPendingTimeout)
	// late callback still resolves it
	if err := e.svc.OnDispatchResult(context.Background(), "tr", r.ID, DispatchResult{Status: DispatchSuccess, Ref: "R-late"}); err != nil {
		t.Fatal(err)
	}
	mustState(t, e, r.ID, StateSuccess)
}

func TestDispatchFailedKeepsRuleAndReason(t *testing.T) {
	e := newEnv(t)
	e.ops.next = []DispatchResult{{Status: DispatchFailed, Reason: "address invalid", Rule: "ADDR_CHECK"}}
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	got := mustState(t, e, r.ID, StateFailed)
	if got.FailureRule != "ADDR_CHECK" || got.FailureReason != "address invalid" {
		t.Fatalf("%+v", got)
	}
}

func TestDispatchTransportErrorBecomesPendingNotFailed(t *testing.T) {
	e := newEnv(t)
	e.ops.dispatchE = errors.New("connection reset")
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	mustState(t, e, r.ID, StateDispatchPending)
}

func TestRevalidateBeforeDispatchCatchesDuplicate(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -2, 0)})
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	r = mustState(t, e, r.ID, StatePendingApproval)
	// Approval takes 2 days; meanwhile another channel sent a birthday gift.
	e.clock.Advance(48 * time.Hour)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.Add(24 * time.Hour)})
	_ = e.svc.OnITSMDecision(context.Background(), "tr", r.ITSMTicketID, DecisionApproved, "COE", "")
	mustState(t, e, r.ID, StateFailed)
	if len(e.ops.keys) != 0 {
		t.Fatal("must not dispatch")
	}
}

func TestToolsPrefillDraftProvenance(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	out, err := e.tools.Call(ctx, amy, "tr", "request_gift.get_prefill_context", json.RawMessage(`{"task_id":"T1"}`))
	if err != nil {
		t.Fatal(err)
	}
	pc := out.(*PrefillContext)
	if pc.SystemValues["recipient_name"] != "Alice Wong" || pc.OpenRequest != nil {
		t.Fatalf("%+v", pc)
	}

	// agent may not prefill sensitive field
	_, err = e.tools.Call(ctx, amy, "tr", "request_gift.save_draft", json.RawMessage(`{"task_id":"T1","fields":{"delivery_contact":"x"}}`))
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("denylist: %v", err)
	}
	// agent may not set read-only uid
	_, err = e.tools.Call(ctx, amy, "tr", "request_gift.save_draft", json.RawMessage(`{"task_id":"T1","fields":{"uid":"U9"}}`))
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("readonly: %v", err)
	}

	_, err = e.tools.Call(ctx, amy, "tr", "request_gift.save_draft", json.RawMessage(
		`{"task_id":"T1","fields":{"gift_type":"BIRTHDAY","gift_item":"Tea Set","amount_usd":200,"reason":"Birthday gift"},"evidence":{"gift_item":"different from last year"}}`))
	if err != nil {
		t.Fatal(err)
	}

	prev, err := e.tools.Call(ctx, amy, "tr", "request_gift.preview_eligibility", json.RawMessage(`{"task_id":"T1","gift_type":"BIRTHDAY"}`))
	if err != nil || !prev.(EligibilityResult).AllPassed {
		t.Fatalf("preview: %v %+v", err, prev)
	}

	// RM changes gift_item, keeps the rest, then submits.
	f := fields("U1", "BIRTHDAY")
	f["gift_item"] = "Wine Set"
	r, err := e.svc.Submit(ctx, SubmitCommand{TaskID: "T1", Actor: amy, Gesture: "click", IdempotencyKey: "k1", Fields: f})
	if err != nil {
		t.Fatal(err)
	}
	got := mustState(t, e, r.ID, StateSuccess)
	if p := got.Provenance["gift_item"]; !p.EditedByRM || p.AISuggested != "Tea Set" || p.Source != SourceRM {
		t.Fatalf("gift_item provenance %+v", p)
	}
	if p := got.Provenance["gift_type"]; p.EditedByRM || !p.ReviewedByRM || p.Source != SourceAI {
		t.Fatalf("gift_type provenance %+v", p)
	}
	if p := got.Provenance["uid"]; p.Source != SourceSystem {
		t.Fatalf("uid provenance %+v", p)
	}
}

func TestToolsForbiddenForOtherRM(t *testing.T) {
	e := newEnv(t)
	bob := Actor{ID: "rm-bob", Kind: "rm", Permissions: amy.Permissions}
	if _, err := e.tools.Call(context.Background(), bob, "tr", "request_gift.get_prefill_context", json.RawMessage(`{"task_id":"T1"}`)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("got %v", err)
	}
}

func TestHistoryRecordsFullChain(t *testing.T) {
	e := newEnv(t)
	e.hist.Add("U1", GiftRecord{GiftType: "BIRTHDAY", ReceivedAt: now.AddDate(0, -1, 0)})
	r, _ := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	r = mustState(t, e, r.ID, StatePendingApproval)
	_ = e.svc.OnITSMDecision(context.Background(), "tr", r.ITSMTicketID, DecisionApproved, "COE", "")
	var actions []string
	for _, h := range e.tasks.History {
		if h.TaskID != "T1" || h.TraceID != "tr" {
			t.Fatalf("bad event %+v", h)
		}
		actions = append(actions, h.Action)
	}
	want := []string{"submitted", "eligibility_evaluated", "itsm_ticket_created", "itsm_approved", "dispatch_triggered", "dispatch_success"}
	if fmt.Sprint(actions) != fmt.Sprint(want) {
		t.Fatalf("history = %v\nwant      %v", actions, want)
	}
}

func TestTransitionTable(t *testing.T) {
	if StateSuccess.CanTransitionTo(StateDispatching) || StateRejected.CanTransitionTo(StatePendingApproval) {
		t.Fatal("terminal states must not transition")
	}
	if !StateReturned.CanTransitionTo(StatePendingApproval) {
		t.Fatal("returned -> pending approval should be legal")
	}
}
