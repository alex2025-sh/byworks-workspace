package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	gr "bywork.internal/plugins/request-gift/giftrequest"
	"bywork.internal/plugins/request-gift/internal/httpapi"
)

func devConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := ConfigFromEnv(func(k string) string {
		if k == "PLATFORM_ADAPTERS" {
			return "dev"
		}
		if k == "MYSQL_DSN" {
			return os.Getenv("MYSQL_TEST_DSN") // run the API on MySQL when available
		}
		if k == "MYSQL_AUTO_MIGRATE" {
			return "true"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	cfg := devConfig(t)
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
	t.Cleanup(func() { srv.Close(); a.Close() })
	return srv
}

type caller struct {
	t   *testing.T
	url string
}

func rmHeaders(rm, kind, gesture string) http.Header {
	h := http.Header{}
	h.Set(httpapi.HeaderGatewayToken, "dev-gateway")
	h.Set(httpapi.HeaderActorID, rm)
	h.Set(httpapi.HeaderActorKind, kind)
	h.Set(httpapi.HeaderActorPerms, gr.PermRequestGift)
	if gesture != "" {
		h.Set(httpapi.HeaderGesture, gesture)
	}
	return h
}

var rmDev = rmHeaders("rm-dev", "rm", "click")

func bearer(tok string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+tok)
	return h
}

func (c caller) do(method, path string, h http.Header, body any) (int, map[string]any) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.url+path, rd)
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func formFields(uid string) map[string]any {
	return map[string]any{
		"uid": uid, "gift_type": "BIRTHDAY", "gift_item": "Tea set", "amount_usd": 120,
		"recipient_name": "Demo VIP", "delivery_contact": "on file", "reason": "Birthday",
	}
}

func TestDirectDispatchThenHeartbeat(t *testing.T) {
	c := caller{t, newServer(t).URL}
	code, r := c.do("POST", "/v1/tasks/task-dev-1/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-1"), "idempotency_key": "click-1"})
	if code != 200 || r["state"] != string(gr.StateDispatchPending) {
		t.Fatalf("submit: %d %v", code, r)
	}
	id := r["id"].(string)

	// Repeated click with the same key returns the same request.
	code, again := c.do("POST", "/v1/tasks/task-dev-1/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-1"), "idempotency_key": "click-1"})
	if code != 200 || again["id"] != id {
		t.Fatalf("repeat click: %d %v", code, again)
	}
	// A new click session on the same task while one is open is a duplicate.
	if code, e := c.do("POST", "/v1/tasks/task-dev-1/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-1"), "idempotency_key": "click-2"}); code != 409 || e["error"] != "duplicate" {
		t.Fatalf("second request: %d %v", code, e)
	}

	if code, _ := c.do("POST", "/v1/jobs/poll-dispatch", bearer("wrong"), nil); code != 401 {
		t.Fatalf("heartbeat with wrong token: %d", code)
	}
	code, st := c.do("POST", "/v1/jobs/poll-dispatch?limit=50", bearer("dev-job"), nil)
	if code != 200 || st["scanned"] != 1.0 {
		t.Fatalf("heartbeat: %d %v", code, st)
	}
	if code, got := c.do("GET", "/v1/gift-requests/"+id, rmDev, nil); code != 200 || got["state"] != string(gr.StateSuccess) {
		t.Fatalf("after heartbeat: %d %v", code, got)
	}
	if code, _ := c.do("GET", "/v1/gift-requests/"+id, rmHeaders("rm-other", "rm", ""), nil); code != 403 {
		t.Fatalf("other RM reading request: %d", code)
	}
}

func TestApprovalThenDispatchCallback(t *testing.T) {
	c := caller{t, newServer(t).URL}
	code, r := c.do("POST", "/v1/tasks/task-dev-2/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-2"), "idempotency_key": "k"})
	if code != 200 || r["state"] != string(gr.StatePendingApproval) {
		t.Fatalf("submit (Custom source): %d %v", code, r)
	}
	id, ticket := r["id"].(string), r["itsm_ticket_id"].(string)

	if code, _ := c.do("POST", "/v1/callbacks/itsm", bearer("dev-vipops"), map[string]any{"ticket_id": ticket, "decision": "APPROVED"}); code != 401 {
		t.Fatalf("ITSM callback with VIP OPS token: %d", code)
	}
	code, ack := c.do("POST", "/v1/callbacks/itsm", bearer("dev-itsm"), map[string]any{"ticket_id": ticket, "decision": "APPROVED", "level": "COE"})
	if code != 200 || ack["state"] != string(gr.StateDispatchPending) {
		t.Fatalf("ITSM approve: %d %v", code, ack)
	}
	if code, e := c.do("POST", "/v1/callbacks/itsm", bearer("dev-itsm"), map[string]any{"ticket_id": ticket, "decision": "APPROVED"}); code != 409 || e["error"] != "invalid_state" {
		t.Fatalf("repeated ITSM approve: %d %v", code, e)
	}
	code, ack = c.do("POST", "/v1/callbacks/vipops", bearer("dev-vipops"), map[string]any{"request_id": id, "status": "SUCCESS", "ref": "R-77"})
	if code != 200 || ack["state"] != string(gr.StateSuccess) {
		t.Fatalf("VIP OPS success: %d %v", code, ack)
	}
	// Duplicate VIP OPS callbacks are accepted and change nothing.
	if code, _ := c.do("POST", "/v1/callbacks/vipops", bearer("dev-vipops"), map[string]any{"request_id": id, "status": "FAILED"}); code != 200 {
		t.Fatalf("duplicate VIP OPS callback: %d", code)
	}
	if _, got := c.do("GET", "/v1/gift-requests/"+id, rmDev, nil); got["state"] != string(gr.StateSuccess) || got["dispatch_ref"] != "R-77" {
		t.Fatalf("final: %v", got)
	}
}

func TestReturnedThenResubmit(t *testing.T) {
	c := caller{t, newServer(t).URL}
	_, r := c.do("POST", "/v1/tasks/task-dev-2/gift-request/submit", rmDev, map[string]any{"fields": formFields("U-DEV-2"), "idempotency_key": "k1"})
	id, ticket := r["id"].(string), r["itsm_ticket_id"].(string)
	if code, ack := c.do("POST", "/v1/callbacks/itsm", bearer("dev-itsm"), map[string]any{"ticket_id": ticket, "decision": "RETURNED", "reason": "lower amount"}); code != 200 || ack["state"] != string(gr.StateReturned) {
		t.Fatalf("return: %d %v", code, ack)
	}
	f := formFields("U-DEV-2")
	f["amount_usd"] = 80
	code, re := c.do("POST", "/v1/gift-requests/"+id+"/resubmit", rmDev, map[string]any{"fields": f, "idempotency_key": "k2"})
	if code != 200 || re["state"] != string(gr.StatePendingApproval) || re["round"] != 2.0 || re["itsm_ticket_id"] == ticket {
		t.Fatalf("resubmit: %d %v", code, re)
	}
}

func TestSubmitGuards(t *testing.T) {
	c := caller{t, newServer(t).URL}
	body := map[string]any{"fields": formFields("U-DEV-1"), "idempotency_key": "k"}
	cases := []struct {
		name string
		h    http.Header
		body any
		code int
		err  string
	}{
		{"no gateway token", func() http.Header {
			h := rmHeaders("rm-dev", "rm", "click")
			h.Del(httpapi.HeaderGatewayToken)
			return h
		}(), body, 401, "unauthenticated"},
		{"agent identity", rmHeaders("rm-dev", "agent", "click"), body, 403, "not_human_gesture"},
		{"no click gesture", rmHeaders("rm-dev", "rm", ""), body, 403, "not_human_gesture"},
		{"not the task's RM", rmHeaders("rm-other", "rm", "click"), body, 403, "forbidden"},
		{"missing idempotency key", rmDev, map[string]any{"fields": formFields("U-DEV-1")}, 400, "bad_request"},
		{"unknown body field", rmDev, map[string]any{"fields": formFields("U-DEV-1"), "idempotency_key": "k", "actor": "rm-dev"}, 400, "bad_request"},
		{"invalid amount", rmDev, map[string]any{"fields": func() map[string]any { f := formFields("U-DEV-1"); f["amount_usd"] = 99999; return f }(), "idempotency_key": "k"}, 422, "validation_failed"},
	}
	for _, tc := range cases {
		code, e := c.do("POST", "/v1/tasks/task-dev-1/gift-request/submit", tc.h, tc.body)
		if code != tc.code || e["error"] != tc.err {
			t.Errorf("%s: got %d %v, want %d %s", tc.name, code, e, tc.code, tc.err)
		}
	}
	_, e := c.do("POST", "/v1/tasks/task-dev-1/gift-request/submit", rmDev, cases[len(cases)-1].body)
	if fields, _ := e["fields"].([]any); len(fields) != 1 {
		t.Errorf("validation error should list the field: %v", e)
	}
}

func TestRMDraftRouteRejectsAgent(t *testing.T) {
	c := caller{t, newServer(t).URL}
	if code, _ := c.do("PUT", "/v1/tasks/task-dev-1/gift-request/draft", rmHeaders("rm-dev", "agent", ""), map[string]any{"fields": map[string]any{"gift_item": "x"}}); code != 403 {
		t.Fatalf("agent on RM draft route: %d", code)
	}
	code, d := c.do("PUT", "/v1/tasks/task-dev-1/gift-request/draft", rmHeaders("rm-dev", "rm", ""), map[string]any{"fields": map[string]any{"gift_item": "Tea set"}})
	if code != 200 || d["state"] != string(gr.StateDraft) {
		t.Fatalf("RM draft: %d %v", code, d)
	}
}

// ---------- MCP ----------

type headerRT struct{ h http.Header }

func (rt headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range rt.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

func mcpSession(t *testing.T, url string, h http.Header) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-harness", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: headerRT{h}}, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return res, text
}

func TestMCPExposesOnlyTheThreeTools(t *testing.T) {
	srv := newServer(t)
	cs := mcpSession(t, srv.URL, rmHeaders("rm-dev", "rm", ""))
	lt, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range lt.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	want := []string{"request_gift.get_prefill_context", "request_gift.preview_eligibility", "request_gift.save_draft"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestMCPToolsActForTheGatewayRM(t *testing.T) {
	srv := newServer(t)
	cs := mcpSession(t, srv.URL, rmHeaders("rm-dev", "rm", ""))

	res, text := callTool(t, cs, "request_gift.get_prefill_context", map[string]any{"task_id": "task-dev-1"})
	if res.IsError || !strings.Contains(text, `"recipient_name":"Demo VIP One"`) {
		t.Fatalf("prefill: %v %s", res.IsError, text)
	}
	res, text = callTool(t, cs, "request_gift.save_draft", map[string]any{
		"task_id": "task-dev-1", "fields": map[string]any{"gift_type": "BIRTHDAY", "gift_item": "Tea set"},
		"evidence": map[string]any{"gift_type": "birthday task"},
	})
	if res.IsError || !strings.Contains(text, `"state":"DRAFT"`) {
		t.Fatalf("save_draft: %v %s", res.IsError, text)
	}
	if res, text = callTool(t, cs, "request_gift.save_draft", map[string]any{"task_id": "task-dev-1", "fields": map[string]any{"delivery_contact": "x"}}); !res.IsError {
		t.Fatalf("agent wrote delivery_contact: %s", text)
	}
	// The draft the agent saved is marked as an AI suggestion.
	c := caller{t, srv.URL}
	_, prefill := callTool(t, cs, "request_gift.get_prefill_context", map[string]any{"task_id": "task-dev-1"})
	var pc struct {
		OpenRequest struct{ ID string } `json:"open_request"`
	}
	_ = json.Unmarshal([]byte(prefill), &pc)
	_, got := c.do("GET", "/v1/gift-requests/"+pc.OpenRequest.ID, rmDev, nil)
	prov, _ := got["provenance"].(map[string]any)
	if gt, _ := prov["gift_type"].(map[string]any); gt["source"] != "ai" {
		t.Fatalf("provenance = %v", prov)
	}
}

func TestMCPRejectsMissingOrForeignIdentity(t *testing.T) {
	srv := newServer(t)
	noToken := rmHeaders("rm-dev", "rm", "")
	noToken.Del(httpapi.HeaderGatewayToken)
	if res, _ := callTool(t, mcpSession(t, srv.URL, noToken), "request_gift.get_prefill_context", map[string]any{"task_id": "task-dev-1"}); !res.IsError {
		t.Fatal("tool call without gateway token succeeded")
	}
	if res, _ := callTool(t, mcpSession(t, srv.URL, rmHeaders("rm-other", "rm", "")), "request_gift.get_prefill_context", map[string]any{"task_id": "task-dev-1"}); !res.IsError {
		t.Fatal("RM read another RM's task")
	}
	if res, _ := callTool(t, mcpSession(t, srv.URL, rmHeaders("rm-dev", "agent", "")), "request_gift.get_prefill_context", map[string]any{"task_id": "task-dev-1"}); !res.IsError {
		t.Fatal("non-RM identity accepted")
	}
}

func TestConfigRefusesUnimplementedAdapters(t *testing.T) {
	for _, v := range []string{"", "platform", "http"} { // "http" without URLs and tokens must fail too
		if _, err := ConfigFromEnv(func(k string) string {
			if k == "PLATFORM_ADAPTERS" {
				return v
			}
			return ""
		}); err == nil {
			t.Errorf("PLATFORM_ADAPTERS=%q accepted", v)
		}
	}
}
