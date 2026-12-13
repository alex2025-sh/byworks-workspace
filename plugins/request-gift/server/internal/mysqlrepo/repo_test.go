package mysqlrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

// The SQL generated column and State.Terminal() must agree, or the
// "one open request per task" constraint drifts from the state machine.
func TestTerminalStatesMatchStateMachine(t *testing.T) {
	all := []gr.State{gr.StateDraft, gr.StatePendingApproval, gr.StateITSMCreateFailed, gr.StateReturned,
		gr.StateRejected, gr.StateDispatching, gr.StateDispatchPending, gr.StateDispatchPendingTimeout,
		gr.StateSuccess, gr.StateFailed}
	var want []string
	for _, s := range all {
		if s.Terminal() {
			want = append(want, "'"+string(s)+"'")
		}
	}
	var got []string
	for _, s := range terminalStates {
		got = append(got, "'"+string(s)+"'")
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("terminalStates = %v, Terminal() says %v", got, want)
	}
	inSQL := "IN (" + strings.Join(got, ", ") + ")"
	for _, s := range got {
		if !strings.Contains(Schema, s) {
			t.Fatalf("schema.sql generated column is missing %s (want %s)", s, inSQL)
		}
	}
}

// openDB connects to MYSQL_TEST_DSN and recreates the tables. Tests that need
// a database are skipped when the variable is unset.
func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN not set")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	for _, tbl := range []string{"gift_request_idempotency", "gift_request"} {
		if _, err := db.ExecContext(ctx, "DROP TABLE IF EXISTS "+tbl); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil { // idempotent
		t.Fatal(err)
	}
	return db
}

var t0 = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

func newReq(id, task string) *gr.GiftRequest {
	return &gr.GiftRequest{
		ID: id, TaskID: task, TaskType: "VIP_BIRTHDAY", UID: "U1", RMID: "rm-amy", Round: 1, State: gr.StateDraft,
		Fields:     map[string]any{"uid": "U1", "gift_type": "BIRTHDAY", "amount_usd": 200.0},
		Provenance: map[string]gr.Provenance{"uid": {Source: gr.SourceSystem, Evidence: "Task " + task}},
		CreatedAt:  t0, UpdatedAt: t0,
	}
}

func TestRoundTripAndOptimisticLock(t *testing.T) {
	ctx := context.Background()
	repo := New(openDB(t))
	g := newReq("gr-1", "T1")
	g.IdempotencyKeys = []string{"k1"}
	if err := repo.Create(ctx, g); err != nil {
		t.Fatal(err)
	}
	if g.Version != 1 {
		t.Fatalf("version = %d", g.Version)
	}
	got, err := repo.Get(ctx, "gr-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Fields["gift_type"] != "BIRTHDAY" || got.Provenance["uid"].Source != gr.SourceSystem || !slices.Equal(got.IdempotencyKeys, []string{"k1"}) {
		t.Fatalf("round trip lost data: %+v", got)
	}

	stale := *got
	got.State = gr.StatePendingApproval
	got.ITSMTicketID = "ITSM-1"
	got.IdempotencyKeys = append(got.IdempotencyKeys, "k2")
	if err := repo.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Version != 2 {
		t.Fatalf("version after update = %d", got.Version)
	}
	stale.State = gr.StateDispatching
	if err := repo.Update(ctx, &stale); !errors.Is(err, gr.ErrConflict) {
		t.Fatalf("stale update: err = %v, want ErrConflict", err)
	}
	missing := newReq("gr-nope", "T9")
	missing.Version = 1
	if err := repo.Update(ctx, missing); !errors.Is(err, gr.ErrNotFound) {
		t.Fatalf("missing update: err = %v, want ErrNotFound", err)
	}

	for name, find := range map[string]func() (*gr.GiftRequest, error){
		"ticket":  func() (*gr.GiftRequest, error) { return repo.FindByTicket(ctx, "ITSM-1") },
		"key k2":  func() (*gr.GiftRequest, error) { return repo.FindByIdempotencyKey(ctx, "k2") },
		"open T1": func() (*gr.GiftRequest, error) { return repo.FindOpenByTask(ctx, "T1") },
	} {
		r, err := find()
		if err != nil || r.ID != "gr-1" || r.Version != 2 {
			t.Fatalf("find by %s: %+v, %v", name, r, err)
		}
	}
	if _, err := repo.FindByIdempotencyKey(ctx, "nope"); !errors.Is(err, gr.ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestOneOpenRequestPerTask(t *testing.T) {
	ctx := context.Background()
	repo := New(openDB(t))
	a := newReq("gr-a", "T1")
	if err := repo.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := repo.Create(ctx, newReq("gr-b", "T1")); !errors.Is(err, gr.ErrDuplicate) {
		t.Fatalf("second open request: err = %v, want ErrDuplicate", err)
	}
	// Once the first one is terminal, the task can get a new request.
	a.State = gr.StateRejected
	if err := repo.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.FindOpenByTask(ctx, "T1"); !errors.Is(err, gr.ErrNotFound) {
		t.Fatalf("terminal request still open: %v", err)
	}
	if err := repo.Create(ctx, newReq("gr-c", "T1")); err != nil {
		t.Fatalf("new request after terminal: %v", err)
	}
}

func TestIdempotencyKeyBelongsToOneRequest(t *testing.T) {
	ctx := context.Background()
	repo := New(openDB(t))
	a := newReq("gr-a", "T1")
	a.IdempotencyKeys = []string{"click-1"}
	if err := repo.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := newReq("gr-b", "T2")
	if err := repo.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	b.IdempotencyKeys = []string{"click-1"}
	b.State = gr.StatePendingApproval
	if err := repo.Update(ctx, b); !errors.Is(err, gr.ErrConflict) {
		t.Fatalf("reused key: err = %v, want ErrConflict", err)
	}
	// The failed update rolled back completely.
	got, _ := repo.Get(ctx, "gr-b")
	if got.State != gr.StateDraft || got.Version != 1 {
		t.Fatalf("partial update left behind: %+v", got)
	}
}

func TestITSMTicketLinkedOnce(t *testing.T) {
	ctx := context.Background()
	repo := New(openDB(t))
	for i, task := range []string{"T1", "T2"} {
		g := newReq(fmt.Sprintf("gr-%d", i), task)
		if err := repo.Create(ctx, g); err != nil {
			t.Fatal(err)
		}
		g.ITSMTicketID = "ITSM-7"
		g.State = gr.StatePendingApproval
		err := repo.Update(ctx, g)
		if i == 1 && !errors.Is(err, gr.ErrConflict) {
			t.Fatalf("second link: err = %v, want ErrConflict", err)
		}
	}
}

func TestListByStatesOldestFirst(t *testing.T) {
	ctx := context.Background()
	repo := New(openDB(t))
	clock := t0
	repo.Now = func() time.Time { return clock }
	for i, st := range []gr.State{gr.StateDispatchPending, gr.StatePendingApproval, gr.StateDispatching, gr.StateDispatchPending} {
		clock = t0.Add(time.Duration(10-i) * time.Minute) // later rows are older
		g := newReq(fmt.Sprintf("gr-%d", i), fmt.Sprintf("T%d", i))
		g.State = st
		if err := repo.Create(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	got, err := repo.ListByStates(ctx, []gr.State{gr.StateDispatching, gr.StateDispatchPending}, 2)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range got {
		ids = append(ids, g.ID)
	}
	if !slices.Equal(ids, []string{"gr-3", "gr-2"}) {
		t.Fatalf("ids = %v, want [gr-3 gr-2]", ids)
	}
}

// ---------- the state machine on MySQL ----------

type countingITSM struct{ n atomic.Int32 }

func (c *countingITSM) CreateTicket(context.Context, *gr.GiftRequest, []string) (gr.ITSMTicket, error) {
	n := c.n.Add(1)
	return gr.ITSMTicket{ID: fmt.Sprintf("ITSM-%d", n)}, nil
}

type countingOps struct{ n atomic.Int32 }

func (c *countingOps) Dispatch(context.Context, *gr.GiftRequest, string) (gr.DispatchResult, error) {
	c.n.Add(1)
	return gr.DispatchResult{Status: gr.DispatchSuccess, Ref: "R-1"}, nil
}
func (c *countingOps) GetDispatchResult(context.Context, string, string) (gr.DispatchResult, error) {
	return gr.DispatchResult{Status: gr.DispatchSuccess, Ref: "R-1"}, nil
}

type randIDs struct{ n atomic.Int64 }

func (r *randIDs) New() string { return fmt.Sprintf("gr-%d-%d", time.Now().UnixNano(), r.n.Add(1)) }

func TestDoubleClickOnMySQLDispatchesOnce(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	amy := gr.Actor{ID: "rm-amy", Kind: "rm", Permissions: []string{gr.PermRequestGift}}
	schema := gr.FormSchema{Version: "dev-1", Fields: []gr.FieldDef{
		{Key: "uid", Type: "string", Required: true, ReadOnly: true},
		{Key: "gift_type", Type: "enum", Required: true, Options: []string{"BIRTHDAY"}},
	}}
	for i := 0; i < 20; i++ {
		task := fmt.Sprintf("T%d", i)
		itsm, ops := &countingITSM{}, &countingOps{}
		svc := &gr.Service{
			Cfg: gr.DefaultConfig(), Repo: New(db),
			Tasks:   &gr.MemTasks{Tasks: map[string]gr.Task{task: {ID: task, Type: "VIP_BIRTHDAY", UID: "U1", AssigneeRM: "rm-amy"}}},
			Schemas: gr.StaticSchema(schema),
			Eligibility: gr.Eligibility{
				Profiles: gr.MemProfiles{"U1": {UID: "U1", Tier: 5, Source: "Organic"}},
				History:  &gr.MemGiftHistory{}, Config: gr.MemThresholds{"BIRTHDAY": 4},
			},
			ITSM: itsm, VIPOps: ops, Clock: &gr.FixedClock{T: t0}, IDs: &randIDs{},
		}
		if _, err := svc.SaveDraft(ctx, gr.DraftCommand{TaskID: task, Actor: amy, Source: gr.SourceRM, Fields: map[string]any{"gift_type": "BIRTHDAY"}}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make([]error, 3)
		for j := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[j] = svc.Submit(ctx, gr.SubmitCommand{TaskID: task, Actor: amy, Gesture: "click", IdempotencyKey: task + "-click",
					Fields: map[string]any{"uid": "U1", "gift_type": "BIRTHDAY"}})
			}()
		}
		wg.Wait()
		if n := itsm.n.Load() + ops.n.Load(); n != 1 {
			t.Fatalf("%s: %d external submissions, want 1 (errs=%v)", task, n, errs)
		}
		for _, err := range errs {
			if err != nil && !errors.Is(err, gr.ErrConflict) && !errors.Is(err, gr.ErrDuplicate) {
				t.Fatalf("%s: unexpected error %v", task, err)
			}
		}
	}
}
