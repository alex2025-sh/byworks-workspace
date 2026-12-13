package giftrequest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// In-memory adapters for local development, evals and tests.

type MemRepo struct {
	mu   sync.Mutex
	byID map[string][]byte
}

func NewMemRepo() *MemRepo { return &MemRepo{byID: map[string][]byte{}} }

type stored struct {
	R    GiftRequest `json:"r"`
	Keys []string    `json:"keys"`
}

func (m *MemRepo) put(r *GiftRequest) {
	b, _ := json.Marshal(stored{*r, r.IdempotencyKeys})
	m.byID[r.ID] = b
}

func (m *MemRepo) load(id string) *GiftRequest {
	b, ok := m.byID[id]
	if !ok {
		return nil
	}
	var s stored
	_ = json.Unmarshal(b, &s)
	s.R.IdempotencyKeys = s.Keys
	return &s.R
}

func (m *MemRepo) Create(_ context.Context, r *GiftRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byID[r.ID]; ok {
		return fmt.Errorf("duplicate id %s", r.ID)
	}
	for id := range m.byID {
		if o := m.load(id); o.TaskID == r.TaskID && o.State.Open() {
			return ErrDuplicate // unique (task_id) where state is open
		}
	}
	if m.keyOwnedByOther(r) {
		return ErrConflict
	}
	r.Version = 1
	m.put(r)
	return nil
}

func (m *MemRepo) Update(_ context.Context, r *GiftRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.load(r.ID)
	if cur == nil {
		return ErrNotFound
	}
	if cur.Version != r.Version || m.keyOwnedByOther(r) {
		return ErrConflict
	}
	r.Version++
	m.put(r)
	return nil
}

// keyOwnedByOther mirrors the primary key on idempotency keys in SQL: a key
// belongs to exactly one request. Caller holds m.mu.
func (m *MemRepo) keyOwnedByOther(r *GiftRequest) bool {
	for id := range m.byID {
		if id == r.ID {
			continue
		}
		o := m.load(id)
		for _, k := range r.IdempotencyKeys {
			if slices.Contains(o.IdempotencyKeys, k) {
				return true
			}
		}
	}
	return false
}

func (m *MemRepo) Get(_ context.Context, id string) (*GiftRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.load(id); r != nil {
		return r, nil
	}
	return nil, ErrNotFound
}

func (m *MemRepo) find(pred func(*GiftRequest) bool) (*GiftRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.byID {
		if r := m.load(id); pred(r) {
			return r, nil
		}
	}
	return nil, ErrNotFound
}

func (m *MemRepo) FindOpenByTask(_ context.Context, taskID string) (*GiftRequest, error) {
	return m.find(func(r *GiftRequest) bool { return r.TaskID == taskID && r.State.Open() })
}

func (m *MemRepo) FindByIdempotencyKey(_ context.Context, key string) (*GiftRequest, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	return m.find(func(r *GiftRequest) bool {
		for _, k := range r.IdempotencyKeys {
			if k == key {
				return true
			}
		}
		return false
	})
}

func (m *MemRepo) FindByTicket(_ context.Context, ticketID string) (*GiftRequest, error) {
	return m.find(func(r *GiftRequest) bool { return r.ITSMTicketID == ticketID })
}

func (m *MemRepo) ListByStates(_ context.Context, states []State, limit int) ([]*GiftRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*GiftRequest
	for id := range m.byID {
		if r := m.load(id); slices.Contains(states, r.State) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.Before(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

type MemTasks struct {
	mu      sync.Mutex
	Tasks   map[string]Task
	History []HistoryEvent
}

func (m *MemTasks) Get(_ context.Context, id string) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.Tasks[id]
	if !ok {
		return Task{}, ErrNotFound
	}
	return t, nil
}

func (m *MemTasks) AppendHistory(_ context.Context, ev HistoryEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.History = append(m.History, ev)
	return nil
}

type MemProfiles map[string]VIPProfile

func (m MemProfiles) Get(_ context.Context, uid string) (VIPProfile, error) {
	p, ok := m[uid]
	if !ok {
		return VIPProfile{}, ErrNotFound
	}
	return p, nil
}

type MemGiftHistory struct {
	mu   sync.Mutex
	Recs map[string][]GiftRecord
	Err  error
}

func (m *MemGiftHistory) List(_ context.Context, uid string, since time.Time) ([]GiftRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Err != nil {
		return nil, m.Err
	}
	var out []GiftRecord
	for _, r := range m.Recs[uid] {
		if !r.ReceivedAt.Before(since) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (m *MemGiftHistory) Add(uid string, r GiftRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Recs == nil {
		m.Recs = map[string][]GiftRecord{}
	}
	m.Recs[uid] = append(m.Recs[uid], r)
}

type MemThresholds map[string]int

func (m MemThresholds) TierThreshold(_ context.Context, gt string) (int, bool, error) {
	v, ok := m[gt]
	return v, ok, nil
}

type StaticSchema FormSchema

func (s StaticSchema) Current(context.Context) (FormSchema, error) { return FormSchema(s), nil }

type FixedClock struct {
	mu sync.Mutex
	T  time.Time
}

func (c *FixedClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.T }
func (c *FixedClock) Advance(d time.Duration) { c.mu.Lock(); c.T = c.T.Add(d); c.mu.Unlock() }

type SeqIDs struct {
	mu sync.Mutex
	n  int
}

func (s *SeqIDs) New() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("gr-%03d", s.n)
}
