// Package session persists conversations in the single core.db.
package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yyZe0122/yunmengze-agent/pkg/providerapi"
)

type Mode string

const (
	Agent Mode = "agent"
	Plan  Mode = "plan"
)

func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "agent":
		return Agent, nil
	case "plan":
		return Plan, nil
	}
	return "", fmt.Errorf("mode must be plan or agent")
}

type Session struct {
	SummaryReplay  *providerapi.Replay `json:"summary_replay,omitempty"`
	ID             string              `json:"id"`
	ParentID       string              `json:"parent_id,omitempty"`
	Kind           string              `json:"kind"`
	Title          string              `json:"title"`
	Workspace      string              `json:"workspace"`
	Mode           Mode                `json:"mode"`
	Model          string              `json:"model"`
	Summary        string              `json:"summary,omitempty"`
	SummaryThrough int64               `json:"summary_through,omitempty"`
	CreatedAt      string              `json:"created_at"`
	UpdatedAt      string              `json:"updated_at"`
}
type Record struct {
	ID        int64               `json:"id"`
	Message   providerapi.Message `json:"message"`
	Usage     providerapi.Usage   `json:"usage"`
	CreatedAt string              `json:"created_at"`
}
type Store struct{ db *sql.DB }

var ErrBusy = errors.New("session is already running")

func New(db *sql.DB) *Store { return &Store{db: db} }
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

const columns = `session_id,parent_id,kind,title,workspace,mode,model,summary,summary_through,created_at,updated_at,summary_replay`
const leaseDuration = 2 * time.Minute

// writeSession locks before checking the lease and taking the write timestamp.
// A nil owner skips the lease check. An empty owner requires an inactive lease.
func (s *Store) writeSession(ctx context.Context, id string, owner *string, write func(*sql.Conn, time.Time) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	cleanupCtx := context.WithoutCancel(ctx)
	committed := false
	defer func() {
		if !committed {
			// A context error can race with BEGIN, so also try after a failed BEGIN.
			_, _ = conn.ExecContext(cleanupCtx, "ROLLBACK")
		}
	}()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	var leaseOwner, leaseUntil string
	if owner != nil {
		err := conn.QueryRowContext(ctx, `SELECT lease_owner,lease_until FROM chat_sessions WHERE session_id=?`, id).Scan(&leaseOwner, &leaseUntil)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBusy
		}
		if err != nil {
			return err
		}
	}
	stamp := time.Now().UTC()
	if owner != nil && activeLeaseOwner(leaseOwner, leaseUntil, stamp) != *owner {
		return ErrBusy
	}
	if err := write(conn, stamp); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = conn.ExecContext(cleanupCtx, "COMMIT")
	committed = err == nil
	return err
}

func activeLeaseOwner(owner, expiry string, stamp time.Time) string {
	until, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil || !stamp.Before(until) {
		return ""
	}
	return owner
}

type scanner interface{ Scan(...any) error }

func scan(row scanner) (Session, error) {
	var s Session
	var replay string
	err := row.Scan(&s.ID, &s.ParentID, &s.Kind, &s.Title, &s.Workspace, &s.Mode, &s.Model, &s.Summary, &s.SummaryThrough, &s.CreatedAt, &s.UpdatedAt, &replay)
	if err == nil && replay != "" {
		err = json.Unmarshal([]byte(replay), &s.SummaryReplay)
	}
	return s, err
}
func (s *Store) Create(ctx context.Context, item Session) (Session, error) {
	var err error
	item.Mode, err = ParseMode(string(item.Mode))
	if err != nil {
		return item, err
	}
	if item.Workspace == "" {
		return item, errors.New("session workspace is required")
	}
	item.ID = NewID()
	item.CreatedAt = now()
	item.UpdatedAt = item.CreatedAt
	if item.Kind == "" {
		item.Kind = "general"
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO chat_sessions(session_id,parent_id,kind,title,workspace,mode,model,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, item.ID, item.ParentID, item.Kind, item.Title, item.Workspace, item.Mode, item.Model, item.CreatedAt, item.UpdatedAt)
	return item, err
}
func (s *Store) Get(ctx context.Context, id string) (Session, error) {
	return scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM chat_sessions WHERE session_id=?`, id))
}
func (s *Store) List(ctx context.Context, workspace string) ([]Session, error) {
	query := `SELECT ` + columns + ` FROM chat_sessions WHERE parent_id=''`
	var args []any
	if workspace != "" {
		query += ` AND workspace=?`
		args = append(args, workspace)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY updated_at DESC,session_id LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
func (s *Store) Configure(ctx context.Context, id string, mode Mode, model string) error {
	normalized, err := ParseMode(string(mode))
	if err != nil {
		return err
	}
	unowned := ""
	return s.writeSession(ctx, id, &unowned, func(conn *sql.Conn, stamp time.Time) error {
		_, err := conn.ExecContext(ctx, `UPDATE chat_sessions SET mode=?,model=?,updated_at=? WHERE session_id=?`, normalized, model, stamp.Format(time.RFC3339Nano), id)
		return err
	})
}
func (s *Store) Append(ctx context.Context, id string, message providerapi.Message, usage providerapi.Usage) (int64, error) {
	return s.append(ctx, id, nil, message, usage)
}

func (s *Store) AppendWithLease(ctx context.Context, id, token string, message providerapi.Message, usage providerapi.Usage) (int64, error) {
	if token == "" {
		return 0, ErrBusy
	}
	return s.append(ctx, id, &token, message, usage)
}

func (s *Store) append(ctx context.Context, id string, token *string, message providerapi.Message, usage providerapi.Usage) (int64, error) {
	raw, err := json.Marshal(message)
	if err != nil {
		return 0, err
	}
	u, err := json.Marshal(usage)
	if err != nil {
		return 0, err
	}
	title := ""
	if message.Role == providerapi.RoleUser {
		r := []rune(message.Content)
		if len(r) > 80 {
			r = r[:80]
		}
		title = string(r)
	}
	var recordID int64
	err = s.writeSession(ctx, id, token, func(conn *sql.Conn, stamp time.Time) error {
		createdAt := stamp.Format(time.RFC3339Nano)
		_, err := conn.ExecContext(ctx, `UPDATE chat_sessions SET updated_at=?,title=CASE WHEN title='' THEN ? ELSE title END WHERE session_id=?`, createdAt, title, id)
		if err != nil {
			return err
		}
		result, err := conn.ExecContext(ctx, `INSERT INTO chat_messages(session_id,message,usage,created_at) VALUES(?,?,?,?)`, id, string(raw), string(u), createdAt)
		if err != nil {
			return err
		}
		recordID, err = result.LastInsertId()
		return err
	})
	return recordID, err
}
func (s *Store) Records(ctx context.Context, id string, after int64) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT message_id,message,usage,created_at FROM chat_messages WHERE session_id=? AND message_id>? ORDER BY message_id`, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var m, u string
		if err := rows.Scan(&r.ID, &m, &u, &r.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(m), &r.Message); err != nil {
			return nil, fmt.Errorf("decode message %d: %w", r.ID, err)
		}
		if err := json.Unmarshal([]byte(u), &r.Usage); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PendingTailToolCalls scans backward to the first non-tool message, keeping
// results scoped to that batch even if an older batch reused the same call IDs.
func (s *Store) PendingTailToolCalls(ctx context.Context, id string, after int64) ([]providerapi.ToolCall, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT message_id,message FROM chat_messages WHERE session_id=? AND message_id>? ORDER BY message_id DESC`, id, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var messageID int64
		var raw string
		if err := rows.Scan(&messageID, &raw); err != nil {
			return nil, err
		}
		var message providerapi.Message
		if err := json.Unmarshal([]byte(raw), &message); err != nil {
			return nil, fmt.Errorf("decode message %d: %w", messageID, err)
		}
		if message.Role == providerapi.RoleTool {
			seen[strings.TrimSpace(message.ToolCallID)] = true
			continue
		}
		if message.Role != providerapi.RoleAssistant {
			return nil, nil
		}
		var pending []providerapi.ToolCall
		for _, call := range message.ToolCalls {
			callID := strings.TrimSpace(call.ID)
			if callID == "" || seen[callID] {
				continue
			}
			pending = append(pending, call)
			seen[callID] = true
		}
		return pending, nil
	}
	return nil, rows.Err()
}

func (s *Store) SetSummary(ctx context.Context, id, summary string, through int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_sessions SET summary=?,summary_through=?,summary_replay='' WHERE session_id=?`, summary, through, id)
	return err
}

// Acquire prevents two ymz processes from interleaving a conversation. A crashed
// process releases ownership through expiry; live turns renew every 30 seconds.
func (s *Store) Acquire(ctx context.Context, id string) (string, error) {
	token := NewID()
	unowned := ""
	err := s.writeSession(ctx, id, &unowned, func(conn *sql.Conn, stamp time.Time) error {
		_, err := conn.ExecContext(ctx, `UPDATE chat_sessions SET lease_owner=?,lease_until=? WHERE session_id=?`, token, stamp.Add(leaseDuration).Format(time.RFC3339Nano), id)
		return err
	})
	if err != nil {
		return "", err
	}
	return token, nil
}
func (s *Store) Renew(ctx context.Context, id, token string) error {
	if token == "" {
		return ErrBusy
	}
	return s.writeSession(ctx, id, &token, func(conn *sql.Conn, stamp time.Time) error {
		_, err := conn.ExecContext(ctx, `UPDATE chat_sessions SET lease_until=? WHERE session_id=?`, stamp.Add(leaseDuration).Format(time.RFC3339Nano), id)
		return err
	})
}
func (s *Store) Release(ctx context.Context, id, token string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat_sessions SET lease_owner='',lease_until='' WHERE session_id=? AND lease_owner=?`, id, token)
	return err
}

func (s *Store) SetSummaryWithLease(ctx context.Context, id, token, summary string, through int64, replay *providerapi.Replay) error {
	if token == "" {
		return ErrBusy
	}
	var raw []byte
	if replay != nil {
		var err error
		raw, err = json.Marshal(replay)
		if err != nil {
			return err
		}
	}
	return s.writeSession(ctx, id, &token, func(conn *sql.Conn, _ time.Time) error {
		_, err := conn.ExecContext(ctx, `UPDATE chat_sessions SET summary=?,summary_through=?,summary_replay=? WHERE session_id=?`, summary, through, string(raw), id)
		return err
	})
}
