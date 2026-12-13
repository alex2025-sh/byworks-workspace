// Package extclient holds the HTTP adapters for the two external systems the
// gift flow writes to: ITSM (approval tickets) and VIP OPS (form schema and
// gift dispatch). They implement giftrequest.ITSM, giftrequest.VIPOps and
// giftrequest.FormSchemas, so the service does not know whether it talks to
// the real systems or to the mocks in package mockext.
//
// The wire format is ours: ITSM and VIP OPS have no agreed contract yet, so
// the paths and bodies below are what package mockext serves. When the real
// APIs arrive, only this package changes.
package extclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

// Client is a small JSON-over-HTTP client with a bearer token.
type Client struct {
	BaseURL string // e.g. http://mock-external:9090/itsm
	Token   string
	HTTP    *http.Client // nil: a client with a 10s timeout
}

// HTTPError is a non-2xx answer other than 404.
type HTTPError struct {
	Method, URL string
	Status      int
	Body        string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.URL, e.Status, e.Body)
}

var defaultHTTP = &http.Client{Timeout: 10 * time.Second}

func (c Client) do(ctx context.Context, method, path string, header http.Header, in, out any) error {
	u := strings.TrimRight(c.BaseURL, "/") + path
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return gr.ErrNotFound
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return &HTTPError{Method: method, URL: u, Status: resp.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, u, err)
	}
	return nil
}

// ---------- ITSM ----------

// The ticket template is fixed for now (agreed with Rex: no field mapping
// until the real ITSM form is known).
const (
	TicketForm     = "vip-gift-request-v1"
	TicketCategory = "VIP_GIFT"
	TicketPriority = "P3"
)

// CreateTicketRequest is the body of POST {ITSM}/api/tickets.
type CreateTicketRequest struct {
	Form          string            `json:"form"`
	Category      string            `json:"category"`
	Priority      string            `json:"priority"`
	Title         string            `json:"title"`
	Requester     string            `json:"requester"`
	ExternalRef   string            `json:"external_ref"` // gift request id
	ApprovalChain []string          `json:"approval_chain"`
	Details       map[string]string `json:"details"`
}

// CreateTicketResponse is its answer.
type CreateTicketResponse struct {
	TicketID string `json:"ticket_id"`
	URL      string `json:"url"`
}

// ITSM implements giftrequest.ITSM.
type ITSM struct{ Client }

// TicketKey is sent as Idempotency-Key, so a retried create for the same
// round returns the same ticket.
func TicketKey(r *gr.GiftRequest) string { return r.ID + ":" + strconv.Itoa(r.Round) }

func (i ITSM) CreateTicket(ctx context.Context, r *gr.GiftRequest, chain []string) (gr.ITSMTicket, error) {
	details := map[string]string{"uid": r.UID, "task_id": r.TaskID, "round": strconv.Itoa(r.Round)}
	// Only what an approver needs; recipient and delivery contact stay out of ITSM.
	for _, k := range []string{"gift_type", "gift_item", "amount_usd", "reason", "expected_date"} {
		if v, ok := r.Fields[k]; ok && v != nil {
			details[k] = fmt.Sprint(v)
		}
	}
	in := CreateTicketRequest{
		Form:          TicketForm,
		Category:      TicketCategory,
		Priority:      TicketPriority,
		Title:         fmt.Sprintf("VIP gift request %s (%s)", r.ID, r.UID),
		Requester:     r.RMID,
		ExternalRef:   r.ID,
		ApprovalChain: chain,
		Details:       details,
	}
	h := http.Header{}
	h.Set("Idempotency-Key", TicketKey(r))
	var out CreateTicketResponse
	if err := i.do(ctx, http.MethodPost, "/api/tickets", h, in, &out); err != nil {
		return gr.ITSMTicket{}, err
	}
	if out.TicketID == "" {
		return gr.ITSMTicket{}, errors.New("itsm: response has no ticket_id")
	}
	return gr.ITSMTicket{ID: out.TicketID, URL: out.URL}, nil
}

// ---------- VIP OPS ----------

// DispatchRequest is the body of POST {VIP OPS}/api/gifts/dispatch.
type DispatchRequest struct {
	RequestID      string         `json:"request_id"`
	IdempotencyKey string         `json:"idempotency_key"`
	UID            string         `json:"uid"`
	SchemaVersion  string         `json:"schema_version"`
	Fields         map[string]any `json:"fields"`
}

// DispatchResponse is the answer of dispatch and of the status query.
type DispatchResponse struct {
	RequestID string            `json:"request_id"`
	Status    gr.DispatchStatus `json:"status"`
	Ref       string            `json:"ref,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Rule      string            `json:"rule,omitempty"`
}

func (d DispatchResponse) result() (gr.DispatchResult, error) {
	switch d.Status {
	case gr.DispatchSuccess, gr.DispatchPending, gr.DispatchFailed:
	default:
		return gr.DispatchResult{}, fmt.Errorf("vipops: unknown dispatch status %q", d.Status)
	}
	return gr.DispatchResult{Status: d.Status, Ref: d.Ref, Reason: d.Reason, Rule: d.Rule}, nil
}

// VIPOps implements giftrequest.VIPOps and giftrequest.FormSchemas.
type VIPOps struct{ Client }

func (v VIPOps) Dispatch(ctx context.Context, r *gr.GiftRequest, key string) (gr.DispatchResult, error) {
	in := DispatchRequest{RequestID: r.ID, IdempotencyKey: key, UID: r.UID, SchemaVersion: r.SchemaVersion, Fields: r.Fields}
	var out DispatchResponse
	if err := v.do(ctx, http.MethodPost, "/api/gifts/dispatch", nil, in, &out); err != nil {
		return gr.DispatchResult{}, err
	}
	return out.result()
}

func (v VIPOps) GetDispatchResult(ctx context.Context, uid, key string) (gr.DispatchResult, error) {
	q := url.Values{"uid": {uid}, "idempotency_key": {key}}
	var out DispatchResponse
	if err := v.do(ctx, http.MethodGet, "/api/gifts/dispatch?"+q.Encode(), nil, nil, &out); err != nil {
		return gr.DispatchResult{}, err
	}
	return out.result()
}

func (v VIPOps) Current(ctx context.Context) (gr.FormSchema, error) {
	var out gr.FormSchema
	if err := v.do(ctx, http.MethodGet, "/api/gifts/form-schema", nil, nil, &out); err != nil {
		return gr.FormSchema{}, err
	}
	if out.Version == "" || len(out.Fields) == 0 {
		return gr.FormSchema{}, errors.New("vipops: empty form schema")
	}
	return out, nil
}
