package extclient_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	gr "bywork.internal/plugins/request-gift/giftrequest"
	"bywork.internal/plugins/request-gift/internal/devstub"
	"bywork.internal/plugins/request-gift/internal/extclient"
	"bywork.internal/plugins/request-gift/internal/mockext"
)

func setup(t *testing.T, cfg mockext.Config) (*mockext.Mock, extclient.ITSM, extclient.VIPOps) {
	t.Helper()
	cfg.ITSMToken, cfg.VIPOpsToken, cfg.Schema = "itsm-tok", "vip-tok", devstub.Schema
	m := mockext.New(cfg)
	srv := httptest.NewServer(m.Handler())
	t.Cleanup(func() { srv.Close(); m.Close() })
	return m,
		extclient.ITSM{Client: extclient.Client{BaseURL: srv.URL + "/itsm", Token: "itsm-tok"}},
		extclient.VIPOps{Client: extclient.Client{BaseURL: srv.URL + "/vipops", Token: "vip-tok"}}
}

func req(id, item string) *gr.GiftRequest {
	return &gr.GiftRequest{ID: id, TaskID: "t1", UID: "U1", RMID: "rm-1", Round: 1, SchemaVersion: "dev-1",
		Fields: map[string]any{"gift_type": "BIRTHDAY", "gift_item": item, "amount_usd": 120.0, "reason": "Birthday",
			"recipient_name": "Someone", "delivery_contact": "secret"}}
}

func TestCreateTicketIsIdempotentPerRound(t *testing.T) {
	m, itsm, _ := setup(t, mockext.Config{})
	ctx := context.Background()
	r := req("gr-1", "Tea set")
	a, err := itsm.CreateTicket(ctx, r, []string{"COUNTRY_MANAGER", "COE"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := itsm.CreateTicket(ctx, r, []string{"COUNTRY_MANAGER", "COE"})
	if err != nil || b.ID != a.ID {
		t.Fatalf("retry gave %v, %v; want %s", b, err, a.ID)
	}
	r.Round = 2
	c, _ := itsm.CreateTicket(ctx, r, []string{"COUNTRY_MANAGER", "COE"})
	if c.ID == a.ID {
		t.Fatal("a new round must get a new ticket")
	}
	tk := m.Tickets()[0]
	if tk.Creates != 2 || tk.Request.Form != extclient.TicketForm || tk.Request.Details["amount_usd"] != "120" {
		t.Fatalf("ticket: %+v", tk)
	}
	if _, leaked := tk.Request.Details["delivery_contact"]; leaked {
		t.Fatal("delivery contact must not go to ITSM")
	}
}

func TestDispatchPendingThenSuccess(t *testing.T) {
	m, _, vip := setup(t, mockext.Config{PendingQueries: 1})
	ctx := context.Background()
	if _, err := vip.GetDispatchResult(ctx, "U1", "gr-1:1"); !errors.Is(err, gr.ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
	res, err := vip.Dispatch(ctx, req("gr-1", "Tea set"), "gr-1:1")
	if err != nil || res.Status != gr.DispatchPending {
		t.Fatalf("dispatch: %v %v", res, err)
	}
	if res, _ = vip.Dispatch(ctx, req("gr-1", "Tea set"), "gr-1:1"); res.Status != gr.DispatchPending {
		t.Fatalf("repeat dispatch: %v", res)
	}
	if res, _ = vip.GetDispatchResult(ctx, "U1", "gr-1:1"); res.Status != gr.DispatchPending {
		t.Fatalf("first query: %v", res)
	}
	if res, _ = vip.GetDispatchResult(ctx, "U1", "gr-1:1"); res.Status != gr.DispatchSuccess || res.Ref == "" {
		t.Fatalf("second query: %v", res)
	}
	if d := m.Dispatches(); len(d) != 1 || d[0].Calls != 2 {
		t.Fatalf("dispatches: %+v", d)
	}
}

func TestDispatchFailureAndSchema(t *testing.T) {
	_, _, vip := setup(t, mockext.Config{})
	res, err := vip.Dispatch(context.Background(), req("gr-2", "Watch [fail]"), "gr-2:1")
	if err != nil || res.Status != gr.DispatchFailed || res.Rule != "MOCK_RULE_BLOCKED" {
		t.Fatalf("dispatch: %v %v", res, err)
	}
	s, err := vip.Current(context.Background())
	if err != nil || s.Version != devstub.Schema.Version || len(s.Fields) != len(devstub.Schema.Fields) {
		t.Fatalf("schema: %v %v", s, err)
	}
}

func TestWrongTokenIsAnError(t *testing.T) {
	_, itsm, _ := setup(t, mockext.Config{})
	itsm.Token = "nope"
	_, err := itsm.CreateTicket(context.Background(), req("gr-3", "Tea set"), []string{"COE"})
	var he *extclient.HTTPError
	if !errors.As(err, &he) || he.Status != 401 {
		t.Fatalf("got %v", err)
	}
}
