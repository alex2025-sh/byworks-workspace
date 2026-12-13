package giftrequest

import (
	"context"
	"time"
)

// The ports below map 1:1 to platform atomic capabilities (MCP servers).
// The plugin owns none of these connections.

type TaskStore interface {
	Get(ctx context.Context, taskID string) (Task, error)
	AppendHistory(ctx context.Context, ev HistoryEvent) error
}

type VIPProfile struct {
	UID    string
	Name   string
	Tier   int    // e.g. 1..9
	Source string // "Organic", "Referral", "Custom", ...
	Region string
}

type VIPProfiles interface {
	Get(ctx context.Context, uid string) (VIPProfile, error)
}

type GiftRecord struct {
	GiftType   string
	GiftItem   string
	ReceivedAt time.Time
}

type GiftHistory interface {
	// List returns gifts dispatched to uid since the given time.
	List(ctx context.Context, uid string, since time.Time) ([]GiftRecord, error)
}

type EligibilityConfig interface {
	// TierThreshold returns the minimum tier for a gift type; ok=false if not configured.
	TierThreshold(ctx context.Context, giftType string) (min int, ok bool, err error)
}

type FieldDef struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	Type      string   `json:"type"` // string | enum | number | date | text
	Required  bool     `json:"required"`
	ReadOnly  bool     `json:"readOnly,omitempty"`
	Options   []string `json:"options,omitempty"`
	Min       *float64 `json:"min,omitempty"`
	Max       *float64 `json:"max,omitempty"`
	MaxLen    int      `json:"maxLen,omitempty"`
	Sensitive bool     `json:"sensitive,omitempty"`
}

type FormSchema struct {
	Version string     `json:"schemaVersion"`
	Fields  []FieldDef `json:"fields"`
}

type FormSchemas interface {
	// Current returns the gift form schema as issued by VIP OPS.
	Current(ctx context.Context) (FormSchema, error)
}

type ITSMTicket struct {
	ID  string
	URL string
}

type ITSM interface {
	CreateTicket(ctx context.Context, req *GiftRequest, chain []string) (ITSMTicket, error)
}

type DispatchStatus string

const (
	DispatchSuccess DispatchStatus = "SUCCESS"
	DispatchPending DispatchStatus = "PENDING"
	DispatchFailed  DispatchStatus = "FAILED"
)

type DispatchResult struct {
	Status DispatchStatus
	Ref    string // VIP OPS receipt
	Reason string // e.g. "risk review in progress" / failure reason
	Rule   string // actual rule VIP OPS applied on failure
}

type VIPOps interface {
	Dispatch(ctx context.Context, req *GiftRequest, idempotencyKey string) (DispatchResult, error)
	GetDispatchResult(ctx context.Context, uid, idempotencyKey string) (DispatchResult, error)
}

type Repository interface {
	Create(ctx context.Context, r *GiftRequest) error
	// Update must enforce optimistic locking on Version.
	Update(ctx context.Context, r *GiftRequest) error
	Get(ctx context.Context, id string) (*GiftRequest, error)
	FindOpenByTask(ctx context.Context, taskID string) (*GiftRequest, error)
	FindByIdempotencyKey(ctx context.Context, key string) (*GiftRequest, error)
	FindByTicket(ctx context.Context, ticketID string) (*GiftRequest, error)
	// ListByStates returns up to limit requests in any of the given states,
	// least recently updated first. Used by the dispatch poller.
	ListByStates(ctx context.Context, states []State, limit int) ([]*GiftRequest, error)
}

type Clock interface{ Now() time.Time }

type IDGen interface{ New() string }
