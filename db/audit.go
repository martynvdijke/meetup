package db

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// AuditEntry is one append-only audit log record. Actor fields are snapshots
// taken at the time of the action so they survive renames and deletions.
type AuditEntry struct {
	ID            int64     `json:"id"`
	CreatedAt     time.Time `json:"created_at"`
	ActorType     string    `json:"actor_type"`
	ActorID       string    `json:"actor_id"`
	ActorUsername string    `json:"actor_username"`
	ActorRole     string    `json:"actor_role"`
	AuthMethod    string    `json:"auth_method"`
	IP            string    `json:"ip"`
	UserAgent     string    `json:"user_agent"`
	Action        string    `json:"action"`
	EntityType    string    `json:"entity_type"`
	EntityID      string    `json:"entity_id"`
	Summary       string    `json:"summary"`
	Metadata      string    `json:"metadata"`
	Outcome       string    `json:"outcome"`
	HTTPStatus    int       `json:"http_status"`
}

// AuditFilter narrows ListAudit. Zero values mean "no filter".
type AuditFilter struct {
	Actor      string
	Action     string
	EntityType string
	EntityID   string
	IP         string
	Outcome    string
	From       time.Time
	To         time.Time
	Limit      int
	Offset     int
}

const (
	defaultAuditLimit = 50
	maxAuditLimit     = 200
)

// RecordAudit appends one audit entry and returns its id. Metadata may be nil;
// it is stored as JSON. Non-JSON metadata strings are wrapped as {"value":...}
// so the column always holds valid JSON.
func RecordAudit(e AuditEntry) (int64, error) {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	} else {
		e.CreatedAt = e.CreatedAt.UTC()
	}
	if e.Outcome == "" {
		e.Outcome = "success"
	}
	meta := strings.TrimSpace(e.Metadata)
	if meta == "" {
		meta = "{}"
	}
	if !json.Valid([]byte(meta)) {
		b, _ := json.Marshal(map[string]string{"value": meta})
		meta = string(b)
	}
	res, err := DB.Exec(`INSERT INTO audit_log
		(created_at, actor_type, actor_id, actor_username, actor_role, auth_method, ip, user_agent,
		 action, entity_type, entity_id, summary, metadata, outcome, http_status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.CreatedAt.Format(time.RFC3339Nano),
		e.ActorType, e.ActorID, e.ActorUsername, e.ActorRole, e.AuthMethod,
		e.IP, e.UserAgent, e.Action, e.EntityType, e.EntityID, e.Summary, meta, e.Outcome, e.HTTPStatus)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListAudit returns matching audit entries newest first, plus the total number
// of matches before pagination.
func ListAudit(f AuditFilter) ([]AuditEntry, int, error) {
	var where []string
	var args []any

	if a := strings.TrimSpace(f.Actor); a != "" {
		where = append(where, "(actor_username LIKE ? OR actor_id = ?)")
		args = append(args, "%"+a+"%", a)
	}
	if a := strings.TrimSpace(f.Action); a != "" {
		// Exact match or prefix when the caller ends with '*'.
		if strings.HasSuffix(a, "*") {
			where = append(where, "action LIKE ?")
			args = append(args, strings.TrimSuffix(a, "*")+"%")
		} else {
			where = append(where, "action = ?")
			args = append(args, a)
		}
	}
	if v := strings.TrimSpace(f.EntityType); v != "" {
		where = append(where, "entity_type = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.EntityID); v != "" {
		where = append(where, "entity_id = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.IP); v != "" {
		where = append(where, "ip = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Outcome); v != "" {
		where = append(where, "outcome = ?")
		args = append(args, v)
	}
	if !f.From.IsZero() {
		where = append(where, "created_at >= ?")
		args = append(args, f.From.UTC().Format(time.RFC3339Nano))
	}
	if !f.To.IsZero() {
		where = append(where, "created_at <= ?")
		args = append(args, f.To.UTC().Format(time.RFC3339Nano))
	}

	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := DB.QueryRow("SELECT COUNT(*) FROM audit_log"+clause, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := f.Limit
	if limit <= 0 {
		limit = defaultAuditLimit
	}
	if limit > maxAuditLimit {
		limit = maxAuditLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	q := fmt.Sprintf(`SELECT id, created_at, actor_type, actor_id, actor_username, actor_role, auth_method,
		ip, user_agent, action, entity_type, entity_id, summary, metadata, outcome, http_status
		FROM audit_log%s ORDER BY id DESC LIMIT ? OFFSET ?`, clause)
	rows, err := DB.Query(q, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]AuditEntry, 0)
	for rows.Next() {
		var e AuditEntry
		var created string
		if err := rows.Scan(&e.ID, &created, &e.ActorType, &e.ActorID, &e.ActorUsername, &e.ActorRole,
			&e.AuthMethod, &e.IP, &e.UserAgent, &e.Action, &e.EntityType, &e.EntityID, &e.Summary,
			&e.Metadata, &e.Outcome, &e.HTTPStatus); err != nil {
			return nil, 0, err
		}
		e.CreatedAt = parseTimePragmatic(created).UTC()
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}
