package app

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	gr "bywork.internal/plugins/request-gift/giftrequest"
	"bywork.internal/plugins/request-gift/internal/devstub"
	"bywork.internal/plugins/request-gift/internal/mockext"
)

// newHTTPModeServer runs the plugin with PLATFORM_ADAPTERS=http against the
// mock ITSM / VIP OPS, which call the plugin back over real HTTP.
func newHTTPModeServer(t *testing.T, mcfg mockext.Config) (caller, *mockext.Mock, string) {
	t.Helper()
	mcfg.ITSMToken, mcfg.VIPOpsToken = "t-itsm-api", "t-vipops-api"
	mcfg.ITSMCallbackToken, mcfg.VIPOpsCallbackToken = "t-itsm-cb", "t-vipops-cb"
	mcfg.Schema = devstub.Schema
	m := mockext.New(mcfg)
	ext := httptest.NewServer(m.Handler())
	env := map[string]string{
		"PLATFORM_ADAPTERS": "http",
		"ITSM_BASE_URL":     ext.URL + "/itsm", "ITSM_API_TOKEN": "t-itsm-api",
		"VIPOPS_BASE_URL": ext.URL + "/vipops", "VIPOPS_API_TOKEN": "t-vipops-api",
		"GATEWAY_TOKEN": "dev-gateway", "ITSM_CALLBACK_TOKEN": "t-itsm-cb",
		"VIPOPS_CALLBACK_TOKEN": "t-vipops-cb", "JOB_TOKEN": "t-job",
		"MYSQL_DSN": os.Getenv("MYSQL_TEST_DSN"), "MYSQL_AUTO_MIGRATE": "true",
	}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	a, err := Build(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if a.DB != nil {
		for _, q := range []string{"DELETE FROM gift_request_idempotency", "DELETE FROM gift_request"} {
			if _, err := a.DB.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	srv := httptest.NewServer(a.Handler)
	m.SetPluginURL(srv.URL)
	t.Cleanup(func() { m.Close(); srv.Close(); ext.Close(); a.Close() })
	return caller{t, srv.URL}, m, ext.URL
}

func TestHTTPModeApprovalPathEndToEnd(t *testing.T) {
	c, m, ext := newHTTPModeServer(t, mockext.Config{})
	body := map[string]any{"fields": formFields("U-DEV-2"), "idempotency_key": "click-1"}
	code, r := c.do("POST", "/v1/tasks/task-dev-2/gift-request/submit", rmDev, body)
	if code != 200 || r["state"] != string(gr.StatePendingApproval) {
		t.Fatalf("submit: %d %v", code, r)
	}
	ticket, id := r["itsm_ticket_id"].(string), r["id"].(string)
	if len(m.Tickets()) != 1 || m.Tickets()[0].ID != ticket {
		t.Fatalf("mock tickets: %+v, plugin ticket %q", m.Tickets(), ticket)
	}
	// Same click again: no second ticket.
	if code, _ := c.do("POST", "/v1/tasks/task-dev-2/gift-request/submit", rmDev, body); code != 200 || len(m.Tickets()) != 1 {
		t.Fatalf("retry: %d, %d tickets", code, len(m.Tickets()))
	}

	// The approver acts in "ITSM"; the mock calls the plugin back.
	tester := caller{t, ext}
	code, out := tester.do("POST", "/itsm/mock/tickets/"+ticket+"/decision", nil, map[string]any{"decision": "APPROVED", "level": "COE"})
	if code != 200 || out["plugin_status"] != float64(200) {
		t.Fatalf("decision: %d %v", code, out)
	}
	if _, r = c.do("GET", "/v1/gift-requests/"+id, rmDev, nil); r["state"] != string(gr.StateDispatchPending) {
		t.Fatalf("after approval: %v", r)
	}
	if code, _ := c.do("POST", "/v1/jobs/poll-dispatch", bearer("t-job"), nil); code != 200 {
		t.Fatalf("poll: %d", code)
	}
	if _, r = c.do("GET", "/v1/gift-requests/"+id, rmDev, nil); r["state"] != string(gr.StateSuccess) || r["dispatch_ref"] == "" {
		t.Fatalf("after poll: %v", r)
	}
	if d := m.Dispatches(); len(d) != 1 || d[0].Calls != 1 {
		t.Fatalf("dispatches: %+v", d)
	}
}

func TestHTTPModeDirectDispatchFailurePushedByVIPOps(t *testing.T) {
	c, m, ext := newHTTPModeServer(t, mockext.Config{PendingQueries: 5})
	code, r := c.do("POST", "/v1/tasks/task-dev-1/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-1"), "idempotency_key": "click-1"})
	if code != 200 || r["state"] != string(gr.StateDispatchPending) {
		t.Fatalf("submit: %d %v", code, r)
	}
	id := r["id"].(string)
	key := m.Dispatches()[0].Key
	code, out := caller{t, ext}.do("POST", "/vipops/mock/dispatch-result", nil,
		map[string]any{"idempotency_key": key, "status": "FAILED", "reason": "address invalid", "rule": "ADDR_CHECK"})
	if code != 200 || out["plugin_status"] != float64(200) {
		t.Fatalf("force result: %d %v", code, out)
	}
	if _, r = c.do("GET", "/v1/gift-requests/"+id, rmDev, nil); r["state"] != string(gr.StateFailed) || r["failure_rule"] != "ADDR_CHECK" {
		t.Fatalf("after push: %v", r)
	}
}

func TestHTTPModeAutoApproveAndDelayedPush(t *testing.T) {
	c, _, _ := newHTTPModeServer(t, mockext.Config{AutoApprove: 50 * time.Millisecond, PendingQueries: 100, CallbackDelay: 50 * time.Millisecond})
	_, r := c.do("POST", "/v1/tasks/task-dev-2/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-2"), "idempotency_key": "click-1"})
	id, _ := r["id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, r = c.do("GET", "/v1/gift-requests/"+id, rmDev, nil); r["state"] == string(gr.StateSuccess) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("never reached SUCCESS without a poll: %v", r)
}
