package db

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuditTableMigrationIdempotent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "test.db")
	if err := Init(p); err != nil {
		t.Fatalf("Init: %v", err)
	}
	// Running migrate again and reopening an existing DB must keep the table.
	if err := migrate(); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	Close()
	if err := Init(p); err != nil {
		t.Fatalf("Init2: %v", err)
	}
	defer Close()

	var name string
	if err := DB.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='audit_log'").Scan(&name); err != nil {
		t.Fatalf("audit_log table missing: %v", err)
	}
	wantCols := []string{"created_at", "actor_type", "actor_id", "actor_username", "actor_role", "auth_method", "ip", "user_agent", "action", "entity_type", "entity_id", "summary", "metadata", "outcome", "http_status"}
	rows, err := DB.Query("PRAGMA table_info(audit_log)")
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var col, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &col, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		have[col] = true
	}
	for _, c := range wantCols {
		if !have[c] {
			t.Errorf("audit_log missing column %q", c)
		}
	}
	idx := map[string]bool{}
	irows, err := DB.Query("SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='audit_log'")
	if err != nil {
		t.Fatal(err)
	}
	defer irows.Close()
	for irows.Next() {
		var n string
		if err := irows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		idx[n] = true
	}
	for _, want := range []string{"idx_audit_created_at", "idx_audit_action", "idx_audit_entity", "idx_audit_ip", "idx_audit_actor_username"} {
		if !idx[want] {
			t.Errorf("missing index %s", want)
		}
	}
}

func TestRecordAndListAudit(t *testing.T) {
	tmpDB(t)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	id1, err := RecordAudit(AuditEntry{
		CreatedAt: base, ActorType: "admin", ActorID: "1", ActorUsername: "alice", ActorRole: "admin",
		AuthMethod: "session", IP: "203.0.113.10", UserAgent: "ua-1", Action: "event.create",
		EntityType: "event", EntityID: "7", Summary: "alice created event #7", Metadata: `{"name":"Launch"}`,
		Outcome: "success", HTTPStatus: 200,
	})
	if err != nil || id1 == 0 {
		t.Fatalf("record 1: id=%d err=%v", id1, err)
	}
	_, _ = RecordAudit(AuditEntry{
		CreatedAt: base.Add(time.Hour), ActorType: "anonymous", ActorUsername: "bob",
		AuthMethod: "password", IP: "203.0.113.11", Action: "auth.login.failure",
		EntityType: "session", Summary: "failed login", Metadata: "not-json", Outcome: "failure", HTTPStatus: 401,
	})
	_, _ = RecordAudit(AuditEntry{
		CreatedAt: base.Add(2 * time.Hour), ActorType: "admin", ActorID: "1", ActorUsername: "alice",
		AuthMethod: "session", IP: "203.0.113.10", Action: "event.update",
		EntityType: "event", EntityID: "7", Summary: "alice updated event #7",
		Metadata: `{"changed_fields":["name"]}`, HTTPStatus: 200,
	})

	all, total, err := ListAudit(AuditFilter{})
	if err != nil || total != 3 || len(all) != 3 {
		t.Fatalf("all: total=%d len=%d err=%v", total, len(all), err)
	}
	// Newest first.
	if all[0].Action != "event.update" || all[2].Action != "event.create" {
		t.Fatalf("order not newest first: %s .. %s", all[0].Action, all[2].Action)
	}
	// Non-JSON metadata is normalised to valid JSON.
	if !strings.Contains(all[1].Metadata, "not-json") || !strings.HasPrefix(all[1].Metadata, "{") {
		t.Fatalf("metadata not wrapped: %q", all[1].Metadata)
	}
	if all[2].CreatedAt.UTC() != base {
		t.Fatalf("created_at roundtrip: got %v want %v", all[2].CreatedAt.UTC(), base)
	}

	cases := []struct {
		name   string
		filter AuditFilter
		want   int
	}{
		{"actor username", AuditFilter{Actor: "alice"}, 2},
		{"actor id", AuditFilter{Actor: "1"}, 2},
		{"actor other", AuditFilter{Actor: "bob"}, 1},
		{"action exact", AuditFilter{Action: "event.create"}, 1},
		{"action prefix", AuditFilter{Action: "event.*"}, 2},
		{"entity", AuditFilter{EntityType: "event", EntityID: "7"}, 2},
		{"ip", AuditFilter{IP: "203.0.113.11"}, 1},
		{"outcome", AuditFilter{Outcome: "failure"}, 1},
		{"from", AuditFilter{From: base.Add(90 * time.Minute)}, 1},
		{"to", AuditFilter{To: base.Add(30 * time.Minute)}, 1},
		{"range", AuditFilter{From: base.Add(30 * time.Minute), To: base.Add(90 * time.Minute)}, 1},
		{"limit", AuditFilter{Limit: 1}, 1},
		{"offset", AuditFilter{Limit: 1, Offset: 1}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, tot, err := ListAudit(tc.filter)
			if err != nil {
				t.Fatalf("ListAudit: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("got %d rows, want %d", len(got), tc.want)
			}
			if tc.filter.Limit == 0 && tot != tc.want {
				t.Fatalf("total = %d, want %d", tot, tc.want)
			}
		})
	}
	// Limit 1 with offset 1 returns the middle row.
	got, total, err := ListAudit(AuditFilter{Limit: 1, Offset: 1})
	if err != nil || total != 3 || len(got) != 1 || got[0].Action != "auth.login.failure" {
		t.Fatalf("pagination: total=%d got=%+v err=%v", total, got, err)
	}
}
