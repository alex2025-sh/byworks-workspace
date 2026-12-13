// Package httpapi exposes the request-gift state machine to the right-panel
// form, ITSM / VIP OPS callbacks and the XXL-Job heartbeat.
//
// Nothing here is reachable by the agent: the agent only gets the three tools
// on the MCP endpoint (see package mcpserver).
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

type Server struct {
	Svc       *gr.Service
	Auth      Auth
	PollBatch int // max requests per heartbeat; default 200
	Log       *slog.Logger
}

const maxBody = 1 << 20

// Register adds the API routes to mux.
func (s *Server) Register(mux *http.ServeMux) {
	// Right-panel form (RM, via gateway).
	mux.HandleFunc("GET /v1/gift-requests/{id}", s.rm(s.get))
	mux.HandleFunc("PUT /v1/tasks/{task_id}/gift-request/draft", s.rm(s.saveDraft))
	mux.HandleFunc("POST /v1/tasks/{task_id}/gift-request/submit", s.rm(s.submit))
	mux.HandleFunc("POST /v1/gift-requests/{id}/resubmit", s.rm(s.resubmit))
	// System callers.
	mux.HandleFunc("POST /v1/callbacks/itsm", s.system(func() string { return s.Auth.ITSMToken }, s.onITSM))
	mux.HandleFunc("POST /v1/callbacks/vipops", s.system(func() string { return s.Auth.VIPOpsToken }, s.onVIPOps))
	mux.HandleFunc("POST /v1/jobs/poll-dispatch", s.system(func() string { return s.Auth.JobToken }, s.pollDispatch))
}

type rmHandler func(w http.ResponseWriter, r *http.Request, actor gr.Actor, trace string)

func (s *Server) rm(h rmHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		actor, err := ActorFromHeaders(s.Auth, r.Header)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "unauthenticated", err)
			return
		}
		h(w, r, actor, TraceID(r.Header))
	}
}

func (s *Server) system(token func() string, h func(w http.ResponseWriter, r *http.Request, trace string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !tokenOK(token(), bearer(r)) {
			writeErr(w, http.StatusUnauthorized, "unauthenticated", errUnauthenticated)
			return
		}
		h(w, r, TraceID(r.Header))
	}
}

// ---------- form ----------

func (s *Server) get(w http.ResponseWriter, r *http.Request, actor gr.Actor, _ string) {
	ctx := r.Context()
	req, err := s.Svc.Repo.Get(ctx, r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	task, err := s.Svc.Tasks.Get(ctx, req.TaskID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if task.AssigneeRM != actor.ID {
		s.fail(w, gr.ErrForbidden)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

type draftBody struct {
	Fields   map[string]any    `json:"fields"`
	Evidence map[string]string `json:"evidence,omitempty"`
}

func (s *Server) saveDraft(w http.ResponseWriter, r *http.Request, actor gr.Actor, trace string) {
	var in draftBody
	if !decode(w, r, &in) {
		return
	}
	if actor.Kind != "rm" { // AI drafts go through the MCP tool, never this route
		s.fail(w, gr.ErrForbidden)
		return
	}
	req, err := s.Svc.SaveDraft(r.Context(), gr.DraftCommand{
		TaskID: r.PathValue("task_id"), Actor: actor, Source: gr.SourceRM,
		Fields: in.Fields, Evidence: in.Evidence, TraceID: trace,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

type submitBody struct {
	Fields         map[string]any `json:"fields"`
	IdempotencyKey string         `json:"idempotency_key"`
}

func (b submitBody) check(w http.ResponseWriter) bool {
	if b.IdempotencyKey == "" || len(b.IdempotencyKey) > 128 {
		writeErr(w, http.StatusBadRequest, "bad_request", errors.New("idempotency_key is required (max 128 chars)"))
		return false
	}
	return true
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request, actor gr.Actor, trace string) {
	var in submitBody
	if !decode(w, r, &in) || !in.check(w) {
		return
	}
	req, err := s.Svc.Submit(r.Context(), gr.SubmitCommand{
		TaskID: r.PathValue("task_id"), Actor: actor, Gesture: r.Header.Get(HeaderGesture),
		IdempotencyKey: in.IdempotencyKey, TraceID: trace, Fields: in.Fields,
	})
	s.respond(w, req, err)
}

func (s *Server) resubmit(w http.ResponseWriter, r *http.Request, actor gr.Actor, trace string) {
	var in submitBody
	if !decode(w, r, &in) || !in.check(w) {
		return
	}
	req, err := s.Svc.Resubmit(r.Context(), gr.ResubmitCommand{
		RequestID: r.PathValue("id"), Actor: actor, Gesture: r.Header.Get(HeaderGesture),
		IdempotencyKey: in.IdempotencyKey, TraceID: trace, Fields: in.Fields,
	})
	s.respond(w, req, err)
}

// respond reports the request's current state. Submit and Resubmit can fail
// after the request was saved (e.g. a transition error while routing); the
// state in the database is then still the truth, so return it with the error.
func (s *Server) respond(w http.ResponseWriter, req *gr.GiftRequest, err error) {
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, req)
}

// ---------- callbacks and jobs ----------

type itsmBody struct {
	TicketID string          `json:"ticket_id"`
	Decision gr.ITSMDecision `json:"decision"`
	Level    string          `json:"level"`
	Reason   string          `json:"reason"`
}

func (s *Server) onITSM(w http.ResponseWriter, r *http.Request, trace string) {
	var in itsmBody
	if !decode(w, r, &in) {
		return
	}
	if in.TicketID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", errors.New("ticket_id is required"))
		return
	}
	switch in.Decision {
	case gr.DecisionApproved, gr.DecisionRejected, gr.DecisionReturned:
	default:
		writeErr(w, http.StatusBadRequest, "bad_request", errors.New("decision must be APPROVED, REJECTED or RETURNED"))
		return
	}
	if err := s.Svc.OnITSMDecision(r.Context(), trace, in.TicketID, in.Decision, in.Level, in.Reason); err != nil {
		s.fail(w, err)
		return
	}
	s.ack(w, r.Context(), func(ctx context.Context) (*gr.GiftRequest, error) { return s.Svc.Repo.FindByTicket(ctx, in.TicketID) })
}

type vipopsBody struct {
	RequestID string            `json:"request_id"`
	Status    gr.DispatchStatus `json:"status"`
	Ref       string            `json:"ref"`
	Reason    string            `json:"reason"`
	Rule      string            `json:"rule"`
}

func (s *Server) onVIPOps(w http.ResponseWriter, r *http.Request, trace string) {
	var in vipopsBody
	if !decode(w, r, &in) {
		return
	}
	if in.RequestID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", errors.New("request_id is required"))
		return
	}
	switch in.Status {
	case gr.DispatchSuccess, gr.DispatchPending, gr.DispatchFailed:
	default:
		writeErr(w, http.StatusBadRequest, "bad_request", errors.New("status must be SUCCESS, PENDING or FAILED"))
		return
	}
	res := gr.DispatchResult{Status: in.Status, Ref: in.Ref, Reason: in.Reason, Rule: in.Rule}
	if err := s.Svc.OnDispatchResult(r.Context(), trace, in.RequestID, res); err != nil {
		s.fail(w, err)
		return
	}
	s.ack(w, r.Context(), func(ctx context.Context) (*gr.GiftRequest, error) { return s.Svc.Repo.Get(ctx, in.RequestID) })
}

func (s *Server) pollDispatch(w http.ResponseWriter, r *http.Request, trace string) {
	limit := s.PollBatch
	if limit <= 0 {
		limit = 200
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 1000 {
			writeErr(w, http.StatusBadRequest, "bad_request", errors.New("limit must be 1..1000"))
			return
		}
		limit = n
	}
	st, err := s.Svc.PollPending(r.Context(), trace, limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	if st.Failed > 0 {
		s.logger().Warn("poll-dispatch had failures", "trace_id", trace, "failed", st.Failed, "errors", st.Errors)
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) ack(w http.ResponseWriter, ctx context.Context, load func(context.Context) (*gr.GiftRequest, error)) {
	req, err := load(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "request_id": req.ID, "state": req.State})
}

// ---------- errors ----------

type errorBody struct {
	Error   string          `json:"error"`
	Message string          `json:"message"`
	Fields  []gr.FieldError `json:"fields,omitempty"`
}

func (s *Server) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// fail maps domain errors to HTTP status codes.
func (s *Server) fail(w http.ResponseWriter, err error) {
	status, code := Status(err)
	if status >= 500 {
		s.logger().Error("request failed", "err", err)
	}
	var ve *gr.ValidationError
	body := errorBody{Error: code, Message: err.Error()}
	if errors.As(err, &ve) {
		body.Fields = ve.Errors
	}
	writeJSON(w, status, body)
}

// Status maps a domain error to an HTTP status and a stable error code.
func Status(err error) (int, string) {
	switch {
	case errors.Is(err, gr.ErrNotHumanGesture):
		return http.StatusForbidden, "not_human_gesture"
	case errors.Is(err, gr.ErrForbidden):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, gr.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, gr.ErrDuplicate):
		return http.StatusConflict, "duplicate"
	case errors.Is(err, gr.ErrConflict):
		return http.StatusConflict, "conflict"
	case errors.Is(err, gr.ErrInvalidState):
		return http.StatusConflict, "invalid_state"
	case errors.Is(err, gr.ErrValidation):
		return http.StatusUnprocessableEntity, "validation_failed"
	}
	return http.StatusInternalServerError, "internal"
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err)
		return false
	}
	return true
}

func writeErr(w http.ResponseWriter, status int, code string, err error) {
	writeJSON(w, status, errorBody{Error: code, Message: err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
