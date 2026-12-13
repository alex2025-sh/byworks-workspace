// Package mockext is a stand-in for the two external systems: ITSM and
// VIP OPS. It serves the API that package extclient calls, keeps everything
// in memory, and calls the plugin back the way the real systems would.
//
// Routes (one process, two prefixes so each system has its own base URL):
//
//	ITSM     POST /itsm/api/tickets                     create (Idempotency-Key required)
//	         GET  /itsm/api/tickets/{id}
//	         GET  /itsm/mock/tickets                    list, for testers
//	         POST /itsm/mock/tickets/{id}/decision      approve / reject / return, then call the plugin back
//	VIP OPS  GET  /vipops/api/gifts/form-schema
//	         POST /vipops/api/gifts/dispatch            idempotent on idempotency_key
//	         GET  /vipops/api/gifts/dispatch?uid=&idempotency_key=
//	         GET  /vipops/mock/dispatches               list, for testers
//	         POST /vipops/mock/dispatch-result          force a result, then call the plugin back
//
// Dispatch behaviour: a gift_item containing "[fail]" fails at once with rule
// MOCK_RULE_BLOCKED; anything else answers PENDING, and then SUCCESS once it
// has been queried PendingQueries times (or pushed back after CallbackDelay).
// Never point a real plugin deployment at this.
package mockext

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gr "bywork.internal/plugins/request-gift/giftrequest"
	"bywork.internal/plugins/request-gift/internal/extclient"
)

// Config sets up the mock.
type Config struct {
	ITSMToken   string // token the plugin must present to ITSM
	VIPOpsToken string // token the plugin must present to VIP OPS

	PluginURL           string // plugin base URL for callbacks, e.g. http://request-gift:8080
	ITSMCallbackToken   string
	VIPOpsCallbackToken string

	AutoApprove    time.Duration // >0: approve every new ticket after this delay
	PendingQueries int           // status queries answered PENDING before SUCCESS
	CallbackDelay  time.Duration // >0: push SUCCESS to the plugin after this delay

	Schema gr.FormSchema
	HTTP   *http.Client
	Log    *slog.Logger
}

// Ticket is an ITSM ticket as the mock keeps it.
type Ticket struct {
	ID        string                        `json:"ticket_id"`
	URL       string                        `json:"url"`
	Key       string                        `json:"idempotency_key"`
	Status    string                        `json:"status"` // OPEN, APPROVED, REJECTED, RETURNED
	Request   extclient.CreateTicketRequest `json:"request"`
	Creates   int                           `json:"creates"` // create calls seen with this key
	CreatedAt time.Time                     `json:"created_at"`
}

// Dispatch is a VIP OPS dispatch as the mock keeps it.
type Dispatch struct {
	Key       string                     `json:"idempotency_key"`
	Request   extclient.DispatchRequest  `json:"request"`
	Result    extclient.DispatchResponse `json:"result"`
	Calls     int                        `json:"calls"`   // dispatch calls seen with this key
	Queries   int                        `json:"queries"` // status queries
	CreatedAt time.Time                  `json:"created_at"`
}

// Mock is the in-memory ITSM + VIP OPS.
type Mock struct {
	cfg Config

	mu         sync.Mutex
	pluginURL  string
	tickets    map[string]*Ticket
	ticketKeys map[string]string // idempotency key -> ticket id
	dispatches map[string]*Dispatch
	n          int
	prefix     string // differs per process, so ticket ids stay unique across mock restarts
	timers     []*time.Timer
}

// New returns a mock with cfg.
func New(cfg Config) *Mock {
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Mock{
		cfg:        cfg,
		pluginURL:  strings.TrimRight(cfg.PluginURL, "/"),
		tickets:    map[string]*Ticket{},
		ticketKeys: map[string]string{},
		dispatches: map[string]*Dispatch{},
		prefix:     strconv.FormatInt(time.Now().Unix(), 36),
	}
}

// SetPluginURL changes where callbacks go (tests start the plugin second).
func (m *Mock) SetPluginURL(u string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pluginURL = strings.TrimRight(u, "/")
}

// Close stops pending auto-approve and callback timers.
func (m *Mock) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.timers {
		t.Stop()
	}
	m.timers = nil
}

// Tickets returns a copy of all tickets, oldest first.
func (m *Mock) Tickets() []Ticket {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Ticket, 0, len(m.tickets))
	for _, t := range m.tickets {
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b Ticket) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// Dispatches returns a copy of all dispatches, oldest first.
func (m *Mock) Dispatches() []Dispatch {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Dispatch, 0, len(m.dispatches))
	for _, d := range m.dispatches {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b Dispatch) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// Handler returns the mock's routes.
func (m *Mock) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	itsm := func(h http.HandlerFunc) http.HandlerFunc { return bearer(m.cfg.ITSMToken, h) }
	mux.HandleFunc("POST /itsm/api/tickets", itsm(m.createTicket))
	mux.HandleFunc("GET /itsm/api/tickets/{id}", itsm(m.getTicket))
	mux.HandleFunc("GET /itsm/mock/tickets", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, m.Tickets()) })
	mux.HandleFunc("POST /itsm/mock/tickets/{id}/decision", m.decide)

	vip := func(h http.HandlerFunc) http.HandlerFunc { return bearer(m.cfg.VIPOpsToken, h) }
	mux.HandleFunc("GET /vipops/api/gifts/form-schema", vip(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, m.cfg.Schema) }))
	mux.HandleFunc("POST /vipops/api/gifts/dispatch", vip(m.dispatch))
	mux.HandleFunc("GET /vipops/api/gifts/dispatch", vip(m.getDispatch))
	mux.HandleFunc("GET /vipops/mock/dispatches", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, m.Dispatches()) })
	mux.HandleFunc("POST /vipops/mock/dispatch-result", m.forceResult)
	return mux
}

// ---------- ITSM ----------

func (m *Mock) createTicket(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		writeErr(w, 400, "Idempotency-Key header is required")
		return
	}
	var in extclient.CreateTicketRequest
	if !decode(w, r, &in) {
		return
	}
	if in.ExternalRef == "" || len(in.ApprovalChain) == 0 {
		writeErr(w, 400, "external_ref and approval_chain are required")
		return
	}
	m.mu.Lock()
	if id, ok := m.ticketKeys[key]; ok {
		t := m.tickets[id]
		t.Creates++
		out := extclient.CreateTicketResponse{TicketID: t.ID, URL: t.URL}
		m.mu.Unlock()
		writeJSON(w, 200, out)
		return
	}
	m.n++
	id := fmt.Sprintf("MOCK-ITSM-%s-%04d", m.prefix, m.n)
	t := &Ticket{ID: id, URL: "http://itsm.mock/tickets/" + id, Key: key, Status: "OPEN", Request: in, Creates: 1, CreatedAt: time.Now().UTC()}
	m.tickets[id] = t
	m.ticketKeys[key] = id
	if m.cfg.AutoApprove > 0 {
		m.timers = append(m.timers, time.AfterFunc(m.cfg.AutoApprove, func() {
			if _, _, err := m.Decide(context.Background(), id, gr.DecisionApproved, in.ApprovalChain[len(in.ApprovalChain)-1], "auto-approved by mock"); err != nil {
				m.cfg.Log.Warn("mock auto-approve failed", "ticket", id, "err", err)
			}
		}))
	}
	m.mu.Unlock()
	m.cfg.Log.Info("mock itsm ticket created", "ticket", id, "external_ref", in.ExternalRef)
	writeJSON(w, 201, extclient.CreateTicketResponse{TicketID: id, URL: t.URL})
}

func (m *Mock) getTicket(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	t, ok := m.tickets[r.PathValue("id")]
	var cp Ticket
	if ok {
		cp = *t
	}
	m.mu.Unlock()
	if !ok {
		writeErr(w, 404, "no such ticket")
		return
	}
	writeJSON(w, 200, cp)
}

type decisionBody struct {
	Decision gr.ITSMDecision `json:"decision"`
	Level    string          `json:"level"`
	Reason   string          `json:"reason"`
}

func (m *Mock) decide(w http.ResponseWriter, r *http.Request) {
	var in decisionBody
	if !decode(w, r, &in) {
		return
	}
	switch in.Decision {
	case gr.DecisionApproved, gr.DecisionRejected, gr.DecisionReturned:
	default:
		writeErr(w, 400, "decision must be APPROVED, REJECTED or RETURNED")
		return
	}
	code, body, err := m.Decide(r.Context(), r.PathValue("id"), in.Decision, in.Level, in.Reason)
	if errors.Is(err, gr.ErrNotFound) {
		writeErr(w, 404, "no such ticket")
		return
	}
	if err != nil {
		writeErr(w, 502, "callback to plugin failed: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"plugin_status": code, "plugin_response": json.RawMessage(body)})
}

// Decide records a decision on a ticket and calls the plugin back, returning
// the plugin's HTTP status and body.
func (m *Mock) Decide(ctx context.Context, id string, d gr.ITSMDecision, level, reason string) (int, []byte, error) {
	m.mu.Lock()
	t, ok := m.tickets[id]
	if ok {
		t.Status = string(d)
	}
	m.mu.Unlock()
	if !ok {
		return 0, nil, gr.ErrNotFound
	}
	return m.callback(ctx, "/v1/callbacks/itsm", m.cfg.ITSMCallbackToken, "mock-itsm-"+id,
		map[string]any{"ticket_id": id, "decision": d, "level": level, "reason": reason})
}

// ---------- VIP OPS ----------

func (m *Mock) dispatch(w http.ResponseWriter, r *http.Request) {
	var in extclient.DispatchRequest
	if !decode(w, r, &in) {
		return
	}
	if in.IdempotencyKey == "" || in.UID == "" || in.RequestID == "" {
		writeErr(w, 400, "request_id, uid and idempotency_key are required")
		return
	}
	m.mu.Lock()
	d, ok := m.dispatches[in.IdempotencyKey]
	if ok {
		d.Calls++
		out := d.Result
		m.mu.Unlock()
		writeJSON(w, 200, out)
		return
	}
	d = &Dispatch{Key: in.IdempotencyKey, Request: in, Calls: 1, CreatedAt: time.Now().UTC()}
	d.Result = extclient.DispatchResponse{RequestID: in.RequestID, Status: gr.DispatchPending, Reason: "mock: risk review in progress"}
	item, _ := in.Fields["gift_item"].(string)
	if strings.Contains(strings.ToLower(item), "[fail]") {
		d.Result = extclient.DispatchResponse{RequestID: in.RequestID, Status: gr.DispatchFailed, Reason: "mock: gift blocked", Rule: "MOCK_RULE_BLOCKED"}
	}
	m.dispatches[in.IdempotencyKey] = d
	out := d.Result
	if out.Status == gr.DispatchPending && m.cfg.CallbackDelay > 0 {
		key := in.IdempotencyKey
		m.timers = append(m.timers, time.AfterFunc(m.cfg.CallbackDelay, func() {
			if _, _, err := m.SetResult(context.Background(), key, extclient.DispatchResponse{Status: gr.DispatchSuccess}); err != nil {
				m.cfg.Log.Warn("mock vipops callback failed", "key", key, "err", err)
			}
		}))
	}
	m.mu.Unlock()
	m.cfg.Log.Info("mock vipops dispatch", "key", in.IdempotencyKey, "status", out.Status)
	writeJSON(w, 200, out)
}

func (m *Mock) getDispatch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	m.mu.Lock()
	d, ok := m.dispatches[q.Get("idempotency_key")]
	if !ok || d.Request.UID != q.Get("uid") {
		m.mu.Unlock()
		writeErr(w, 404, "no such dispatch")
		return
	}
	d.Queries++
	if d.Result.Status == gr.DispatchPending && d.Queries > m.cfg.PendingQueries {
		d.Result.Status, d.Result.Reason = gr.DispatchSuccess, ""
		d.Result.Ref = "MOCK-REF-" + d.Key
	}
	out := d.Result
	m.mu.Unlock()
	writeJSON(w, 200, out)
}

type forceBody struct {
	IdempotencyKey string            `json:"idempotency_key"`
	Status         gr.DispatchStatus `json:"status"`
	Reason         string            `json:"reason"`
	Rule           string            `json:"rule"`
}

func (m *Mock) forceResult(w http.ResponseWriter, r *http.Request) {
	var in forceBody
	if !decode(w, r, &in) {
		return
	}
	if in.Status != gr.DispatchSuccess && in.Status != gr.DispatchFailed {
		writeErr(w, 400, "status must be SUCCESS or FAILED")
		return
	}
	code, body, err := m.SetResult(r.Context(), in.IdempotencyKey, extclient.DispatchResponse{Status: in.Status, Reason: in.Reason, Rule: in.Rule})
	if errors.Is(err, gr.ErrNotFound) {
		writeErr(w, 404, "no such dispatch")
		return
	}
	if err != nil {
		writeErr(w, 502, "callback to plugin failed: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"plugin_status": code, "plugin_response": json.RawMessage(body)})
}

// SetResult settles a dispatch and pushes the result to the plugin.
func (m *Mock) SetResult(ctx context.Context, key string, res extclient.DispatchResponse) (int, []byte, error) {
	m.mu.Lock()
	d, ok := m.dispatches[key]
	if !ok {
		m.mu.Unlock()
		return 0, nil, gr.ErrNotFound
	}
	res.RequestID = d.Request.RequestID
	if res.Status == gr.DispatchSuccess && res.Ref == "" {
		res.Ref = "MOCK-REF-" + key
	}
	d.Result = res
	m.mu.Unlock()
	return m.callback(ctx, "/v1/callbacks/vipops", m.cfg.VIPOpsCallbackToken, "mock-vipops-"+key, res)
}

// ---------- helpers ----------

func (m *Mock) callback(ctx context.Context, path, token, trace string, body any) (int, []byte, error) {
	m.mu.Lock()
	base := m.pluginURL
	m.mu.Unlock()
	if base == "" {
		return 0, nil, errors.New("plugin URL is not set")
	}
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Bywork-Trace-Id", trace)
	resp, err := m.cfg.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if !json.Valid(raw) {
		raw, _ = json.Marshal(string(raw))
	}
	m.cfg.Log.Info("mock callback", "path", path, "status", resp.StatusCode)
	return resp.StatusCode, raw, nil
}

func bearer(token string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			writeErr(w, 401, "bad or missing bearer token")
			return
		}
		h(w, r)
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil {
		writeErr(w, 400, "bad JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
