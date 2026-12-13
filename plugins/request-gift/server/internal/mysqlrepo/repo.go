// Package mysqlrepo is the MySQL / TiDB implementation of giftrequest.Repository.
//
// The full GiftRequest is stored as a JSON document; the columns next to it
// exist only for lookups and constraints (see schema.sql).
package mysqlrepo

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

//go:embed schema.sql
var Schema string

// terminalStates must list exactly the states for which State.Terminal() is
// true; it is repeated in schema.sql's generated column.
var terminalStates = []gr.State{gr.StateRejected, gr.StateSuccess, gr.StateFailed}

const (
	mysqlDupEntry   = 1062
	keyOpenTask     = "uk_gift_request_open_task"
	keyITSMTicket   = "uk_gift_request_itsm_ticket"
	tableIdempotent = "gift_request_idempotency"
)

// Repo implements giftrequest.Repository.
type Repo struct {
	DB  *sql.DB
	Now func() time.Time // row timestamps; defaults to time.Now
}

var _ gr.Repository = (*Repo)(nil)

func New(db *sql.DB) *Repo { return &Repo{DB: db, Now: time.Now} }

// Migrate applies schema.sql. Production can run the same file through its
// own migration tool instead.
func Migrate(ctx context.Context, db *sql.DB) error {
	for _, stmt := range strings.Split(stripComments(Schema), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

func stripComments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func (r *Repo) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *Repo) Create(ctx context.Context, g *gr.GiftRequest) error {
	doc := *g
	doc.Version = 1
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	now := r.now()
	return r.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO gift_request
			(id, task_id, uid, rm_id, state, round, itsm_ticket_id, version, doc, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
			g.ID, g.TaskID, g.UID, g.RMID, string(g.State), g.Round, nullable(g.ITSMTicketID), b, now, now)
		if err != nil {
			return mapDup(err)
		}
		if err := insertKeys(ctx, tx, g.ID, g.IdempotencyKeys, now); err != nil {
			return err
		}
		g.Version = 1
		return nil
	})
}

func (r *Repo) Update(ctx context.Context, g *gr.GiftRequest) error {
	doc := *g
	doc.Version = g.Version + 1
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	now := r.now()
	return r.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE gift_request
			SET state = ?, round = ?, itsm_ticket_id = ?, doc = ?, updated_at = ?, version = version + 1
			WHERE id = ? AND version = ?`,
			string(g.State), g.Round, nullable(g.ITSMTicketID), b, now, g.ID, g.Version)
		if err != nil {
			return mapDup(err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM gift_request WHERE id = ?`, g.ID).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return gr.ErrNotFound
			} else if err != nil {
				return err
			}
			return gr.ErrConflict
		}
		have, err := keysOf(ctx, tx, g.ID)
		if err != nil {
			return err
		}
		var fresh []string
		for _, k := range g.IdempotencyKeys {
			if !have[k] {
				fresh = append(fresh, k)
			}
		}
		if err := insertKeys(ctx, tx, g.ID, fresh, now); err != nil {
			return err
		}
		g.Version++
		return nil
	})
}

func (r *Repo) Get(ctx context.Context, id string) (*gr.GiftRequest, error) {
	return r.one(ctx, `SELECT version, doc FROM gift_request WHERE id = ?`, id)
}

func (r *Repo) FindOpenByTask(ctx context.Context, taskID string) (*gr.GiftRequest, error) {
	return r.one(ctx, `SELECT version, doc FROM gift_request WHERE open_task_id = ?`, taskID)
}

func (r *Repo) FindByIdempotencyKey(ctx context.Context, key string) (*gr.GiftRequest, error) {
	if key == "" {
		return nil, gr.ErrNotFound
	}
	return r.one(ctx, `SELECT g.version, g.doc FROM gift_request g
		JOIN gift_request_idempotency k ON k.request_id = g.id WHERE k.idem_key = ?`, key)
}

func (r *Repo) FindByTicket(ctx context.Context, ticketID string) (*gr.GiftRequest, error) {
	if ticketID == "" {
		return nil, gr.ErrNotFound
	}
	return r.one(ctx, `SELECT version, doc FROM gift_request WHERE itsm_ticket_id = ?`, ticketID)
}

func (r *Repo) ListByStates(ctx context.Context, states []gr.State, limit int) ([]*gr.GiftRequest, error) {
	if len(states) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	args := make([]any, 0, len(states)+1)
	for _, s := range states {
		args = append(args, string(s))
	}
	args = append(args, limit)
	rows, err := r.DB.QueryContext(ctx, `SELECT version, doc FROM gift_request WHERE state IN (?`+
		strings.Repeat(", ?", len(states)-1)+`) ORDER BY updated_at, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*gr.GiftRequest
	for rows.Next() {
		g, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Keys are only needed for submit-time lookups; load them anyway so every
	// returned request is complete.
	for _, g := range out {
		if err := r.loadKeys(ctx, g); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------- helpers ----------

type scanner interface{ Scan(dest ...any) error }

func scan(s scanner) (*gr.GiftRequest, error) {
	var (
		version int
		doc     []byte
	)
	if err := s.Scan(&version, &doc); err != nil {
		return nil, err
	}
	var g gr.GiftRequest
	if err := json.Unmarshal(doc, &g); err != nil {
		return nil, fmt.Errorf("decode gift_request doc: %w", err)
	}
	g.Version = version // the column is authoritative
	return &g, nil
}

func (r *Repo) one(ctx context.Context, query string, args ...any) (*gr.GiftRequest, error) {
	g, err := scan(r.DB.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, gr.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := r.loadKeys(ctx, g); err != nil {
		return nil, err
	}
	return g, nil
}

func (r *Repo) loadKeys(ctx context.Context, g *gr.GiftRequest) error {
	rows, err := r.DB.QueryContext(ctx, `SELECT idem_key FROM `+tableIdempotent+
		` WHERE request_id = ? ORDER BY created_at, idem_key`, g.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	g.IdempotencyKeys = nil
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return err
		}
		g.IdempotencyKeys = append(g.IdempotencyKeys, k)
	}
	return rows.Err()
}

func keysOf(ctx context.Context, tx *sql.Tx, id string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT idem_key FROM `+tableIdempotent+` WHERE request_id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

func insertKeys(ctx context.Context, tx *sql.Tx, id string, keys []string, now time.Time) error {
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+tableIdempotent+
			` (idem_key, request_id, created_at) VALUES (?, ?, ?)`, k, id, now); err != nil {
			if isDup(err) {
				return gr.ErrConflict // key already belongs to another request
			}
			return err
		}
	}
	return nil
}

func (r *Repo) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func isDup(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == mysqlDupEntry
}

func mapDup(err error) error {
	var me *mysql.MySQLError
	if !errors.As(err, &me) || me.Number != mysqlDupEntry {
		return err
	}
	switch {
	case strings.Contains(me.Message, keyOpenTask):
		return gr.ErrDuplicate
	case strings.Contains(me.Message, keyITSMTicket):
		return fmt.Errorf("%w: ITSM ticket already linked to another request", gr.ErrConflict)
	}
	return err
}
