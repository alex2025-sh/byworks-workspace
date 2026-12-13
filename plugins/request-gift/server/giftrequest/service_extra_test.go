package giftrequest

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// A double click (same click-session idempotency key) racing on a saved draft
// must reach VIP OPS / ITSM exactly once: if both requests miss the key lookup,
// the loser hits the optimistic lock before any external call.
func TestConcurrentSubmitOnDraftDispatchesOnce(t *testing.T) {
	for i := 0; i < 50; i++ {
		e := newEnv(t)
		ctx := context.Background()
		if _, err := e.svc.SaveDraft(ctx, DraftCommand{TaskID: "T1", Actor: amy, Source: SourceRM, Fields: map[string]any{"gift_type": "BIRTHDAY"}}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[j] = submit(e, "T1", "U1", "BIRTHDAY", "click-1")
			}()
		}
		wg.Wait()
		if n := len(e.ops.keys) + len(e.itsm.created); n != 1 {
			t.Fatalf("iteration %d: %d external submissions, want 1 (errs=%v)", i, n, errs)
		}
		for _, err := range errs {
			if err != nil && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrDuplicate) {
				t.Fatalf("unexpected error: %v", err)
			}
		}
	}
}

func TestPollPendingResolvesOnlyWaitingRequests(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.ops.next = []DispatchResult{{Status: DispatchPending, Reason: "risk review"}}
	pending, err := submit(e, "T1", "U1", "BIRTHDAY", "k1")
	if err != nil {
		t.Fatal(err)
	}
	mustState(t, e, pending.ID, StateDispatchPending)
	approval, err := submit(e, "T2", "U2", "BIRTHDAY", "k2") // Custom source -> ITSM
	if err != nil {
		t.Fatal(err)
	}
	mustState(t, e, approval.ID, StatePendingApproval)

	e.ops.next = []DispatchResult{{Status: DispatchSuccess, Ref: "R-9"}}
	st, err := e.svc.PollPending(ctx, "job", 10)
	if err != nil {
		t.Fatal(err)
	}
	if st.Scanned != 1 || st.Failed != 0 {
		t.Fatalf("stats = %+v, want 1 scanned, 0 failed", st)
	}
	if got := mustState(t, e, pending.ID, StateSuccess); got.DispatchRef != "R-9" {
		t.Fatalf("ref = %q", got.DispatchRef)
	}
	mustState(t, e, approval.ID, StatePendingApproval)
}
