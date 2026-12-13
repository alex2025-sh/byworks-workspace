// Package devstub provides stand-ins for the platform capabilities (task,
// VIP profile, gift history, thresholds, VIP OPS schema, ITSM, VIP OPS) so the
// service can run end to end locally and in a shadow environment before the
// real adapters exist. Never use it against real customers.
package devstub

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

func f64(v float64) *float64 { return &v }

// Schema mirrors the placeholder fields in the plugin README; the real schema
// comes from VIP OPS.
var Schema = gr.FormSchema{Version: "dev-1", Fields: []gr.FieldDef{
	{Key: "uid", Label: "UID", Type: "string", Required: true, ReadOnly: true},
	{Key: "gift_type", Label: "Gift type", Type: "enum", Required: true, Options: []string{"BIRTHDAY", "RETENTION", "CUSTOM"}},
	{Key: "gift_item", Label: "Gift item", Type: "string", Required: true},
	{Key: "amount_usd", Label: "Amount (USD)", Type: "number", Required: true, Min: f64(1), Max: f64(5000)},
	{Key: "recipient_name", Label: "Recipient", Type: "string", Required: true, MaxLen: 100},
	{Key: "delivery_contact", Label: "Delivery contact", Type: "string", Required: true, Sensitive: true},
	{Key: "reason", Label: "Reason", Type: "text", Required: true, MaxLen: 500},
	{Key: "expected_date", Label: "Expected date", Type: "date"},
}}

// Platform bundles the stand-ins.
type Platform struct {
	Tasks      *gr.MemTasks
	Profiles   gr.MemProfiles
	History    *gr.MemGiftHistory
	Thresholds gr.MemThresholds
	Schemas    gr.StaticSchema
	ITSM       *ITSM
	VIPOps     *VIPOps
}

// New returns a platform seeded with two demo tasks for rm-dev:
// task-dev-1 (VIP 5, Organic: direct dispatch) and task-dev-2 (Custom source:
// goes to ITSM).
func New(now time.Time) *Platform {
	return &Platform{
		Tasks: &gr.MemTasks{Tasks: map[string]gr.Task{
			"task-dev-1": {ID: "task-dev-1", Type: "VIP_BIRTHDAY", UID: "U-DEV-1", AssigneeRM: "rm-dev", Signal: "birthday_in_14d", CreatedAt: now},
			"task-dev-2": {ID: "task-dev-2", Type: "VIP_CHURN_RISK", UID: "U-DEV-2", AssigneeRM: "rm-dev", Signal: "churn_risk", CreatedAt: now},
		}},
		Profiles: gr.MemProfiles{
			"U-DEV-1": {UID: "U-DEV-1", Name: "Demo VIP One", Tier: 5, Source: "Organic", Region: "HK"},
			"U-DEV-2": {UID: "U-DEV-2", Name: "Demo VIP Two", Tier: 3, Source: "Custom", Region: "SG"},
		},
		History:    &gr.MemGiftHistory{},
		Thresholds: gr.MemThresholds{"BIRTHDAY": 4, "RETENTION": 3, "CUSTOM": 6},
		Schemas:    gr.StaticSchema(Schema),
		ITSM:       &ITSM{},
		VIPOps:     &VIPOps{},
	}
}

// ITSM creates numbered tickets; decisions arrive through the callback route.
type ITSM struct{ n atomic.Int64 }

func (i *ITSM) CreateTicket(context.Context, *gr.GiftRequest, []string) (gr.ITSMTicket, error) {
	id := fmt.Sprintf("DEV-ITSM-%d", i.n.Add(1))
	return gr.ITSMTicket{ID: id, URL: "https://itsm.invalid/tickets/" + id}, nil
}

// VIPOps answers PENDING on dispatch, then SUCCESS on the next query, so the
// poller and callback paths can be exercised.
type VIPOps struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (v *VIPOps) Dispatch(_ context.Context, _ *gr.GiftRequest, key string) (gr.DispatchResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.seen == nil {
		v.seen = map[string]bool{}
	}
	v.seen[key] = true
	return gr.DispatchResult{Status: gr.DispatchPending, Reason: "dev stub: risk review"}, nil
}

func (v *VIPOps) GetDispatchResult(_ context.Context, _ string, key string) (gr.DispatchResult, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.seen[key] {
		return gr.DispatchResult{}, gr.ErrNotFound
	}
	return gr.DispatchResult{Status: gr.DispatchSuccess, Ref: "DEV-REF-" + key}, nil
}
