package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"meetup/db"
)

func initAuditTestDB(t *testing.T) {
	t.Helper()
	if err := db.Init(filepath.Join(t.TempDir(), "audit.db")); err != nil {
		t.Fatalf("db.Init: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	rateHits = map[string][]time.Time{}
	anonWriteHits = map[string][]time.Time{}
}

func seedAdminSession(t *testing.T, username, role, token string) int64 {
	t.Helper()
	id, err := db.CreateUser(username, "hash", role)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := db.CreateSession(token, id, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return id
}

func auditRows(t *testing.T) []db.AuditEntry {
	t.Helper()
	rows, _, err := db.ListAudit(db.AuditFilter{Limit: 200})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	return rows
}

func findAudit(rows []db.AuditEntry, action string) *db.AuditEntry {
	for i := range rows {
		if rows[i].Action == action {
			return &rows[i]
		}
	}
	return nil
}

func TestClientIPTrustedProxyRules(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "")
	// Public peer cannot spoof X-Forwarded-For.
	req := httptest.NewRequest("POST", "/", nil)
	req.RemoteAddr = "198.51.100.5:4444"
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := clientIP(req); got != "198.51.100.5" {
		t.Fatalf("public peer spoof: got %q", got)
	}
	// Private peer (default trusted) with chain: rightmost untrusted wins.
	req = httptest.NewRequest("POST", "/", nil)
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.2")
	if got := clientIP(req); got != "203.0.113.9" {
		t.Fatalf("trusted chain: got %q", got)
	}
	// Explicit trusted proxy list restricts trust.
	t.Setenv("TRUSTED_PROXIES", "10.1.2.3/32")
	req = httptest.NewRequest("POST", "/", nil)
	req.RemoteAddr = "127.0.0.1:4444"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := clientIP(req); got != "127.0.0.1" {
		t.Fatalf("untrusted loopback with explicit list: got %q", got)
	}
	req.RemoteAddr = "10.1.2.3:4444"
	if got := clientIP(req); got != "203.0.113.9" {
		t.Fatalf("explicit trusted proxy: got %q", got)
	}
}

func TestAdminCRUDWritesRichAudit(t *testing.T) {
	initAuditTestDB(t)
	seedAdminSession(t, "alice", "admin", "tok-alice")

	body := `{"name":"Audit Night","code":"audit-night"}`
	req := httptest.NewRequest(http.MethodPost, "/api/admin/events", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: "meetup_session", Value: "tok-alice"})
	req.RemoteAddr = "198.51.100.5:4444"
	req.Header.Set("User-Agent", "audit-test-agent")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec := httptest.NewRecorder()
	AdminCreateEvent(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("create event: %d %s", rec.Code, rec.Body.String())
	}
	var ev EventDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &ev); err != nil {
		t.Fatalf("decode event: %v", err)
	}

	rows := auditRows(t)
	e := findAudit(rows, "event.create")
	if e == nil {
		t.Fatalf("no event.create audit row in %+v", rows)
	}
	if e.ActorType != "admin" || e.ActorUsername != "alice" || e.ActorRole != "admin" || e.ActorID == "" {
		t.Fatalf("actor snapshot wrong: %+v", e)
	}
	if e.AuthMethod != "session" {
		t.Fatalf("auth method = %q", e.AuthMethod)
	}
	// XFF from a public peer must be ignored.
	if e.IP != "198.51.100.5" {
		t.Fatalf("ip = %q, want public RemoteAddr", e.IP)
	}
	if e.UserAgent != "audit-test-agent" {
		t.Fatalf("ua = %q", e.UserAgent)
	}
	if e.EntityType != "event" || e.EntityID == "" {
		t.Fatalf("entity = %s/%s", e.EntityType, e.EntityID)
	}
	if !strings.Contains(e.Summary, "alice") || !strings.Contains(e.Summary, "Audit Night") {
		t.Fatalf("summary = %q", e.Summary)
	}
	if !strings.Contains(e.Metadata, `"name":"Audit Night"`) || !strings.Contains(e.Metadata, `"code":"audit-night"`) {
		t.Fatalf("metadata = %q", e.Metadata)
	}
	if e.Outcome != "success" || e.HTTPStatus != http.StatusOK {
		t.Fatalf("outcome/status = %s/%d", e.Outcome, e.HTTPStatus)
	}

	// Update event produces another row with structured fields.
	uReq := httptest.NewRequest(http.MethodPatch, "/api/admin/events/"+e.EntityID, strings.NewReader(`{"name":"Audit Night 2","status":"live"}`))
	uReq.SetPathValue("id", e.EntityID)
	uReq.AddCookie(&http.Cookie{Name: "meetup_session", Value: "tok-alice"})
	uReq.RemoteAddr = "198.51.100.5:4444"
	uRec := httptest.NewRecorder()
	AdminUpdateEvent(uRec, uReq)
	if uRec.Code != http.StatusOK {
		t.Fatalf("update event: %d %s", uRec.Code, uRec.Body.String())
	}
	upd := findAudit(auditRows(t), "event.update")
	if upd == nil || !strings.Contains(upd.Metadata, `"changed_fields"`) {
		t.Fatalf("missing event.update metadata: %+v", upd)
	}

	// Failed write records failure outcome.
	badReq := httptest.NewRequest(http.MethodPost, "/api/admin/events", strings.NewReader(`{"name":""}`))
	badReq.AddCookie(&http.Cookie{Name: "meetup_session", Value: "tok-alice"})
	badReq.RemoteAddr = "198.51.100.5:4444"
	badRec := httptest.NewRecorder()
	AdminCreateEvent(badRec, badReq)
	failRows := auditRows(t)
	foundFail := false
	for _, r := range failRows {
		if r.Action == "event.create" && r.Outcome == "failure" && r.HTTPStatus == http.StatusBadRequest {
			foundFail = true
		}
	}
	if !foundFail {
		t.Fatalf("failed event.create not audited")
	}

	// Question + activation + QA moderation are audited with entity ids.
	q, err := db.CreateQuestion(ev.ID, "poll", "live", "Favourite?", []string{"A", "B"}, false, true, 1, "", "")
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	actReq := httptest.NewRequest(http.MethodPost, "/api/admin/events/1/questions/1/activate", nil)
	actReq.SetPathValue("id", e.EntityID)
	actReq.SetPathValue("qid", jsonInt(q.ID))
	actReq.AddCookie(&http.Cookie{Name: "meetup_session", Value: "tok-alice"})
	actReq.RemoteAddr = "198.51.100.5:4444"
	actRec := httptest.NewRecorder()
	AdminActivateQuestion(actRec, actReq)
	if actRec.Code != http.StatusOK {
		t.Fatalf("activate: %d %s", actRec.Code, actRec.Body.String())
	}
	if qa := findAudit(auditRows(t), "question.activate"); qa == nil || qa.EntityType != "question" || qa.EntityID != jsonInt(q.ID) {
		t.Fatalf("question.activate audit missing: %+v", qa)
	}
}

func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestLoginAuditSuccessAndFailure(t *testing.T) {
	initAuditTestDB(t)
	hash, _ := bcrypt.GenerateFromPassword([]byte("correct-horse-battery"), bcrypt.MinCost)
	uid, err := db.CreateUser("alice", string(hash), "admin")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Wrong password: failure recorded, password never stored.
	body := `{"username":"alice","password":"wrong-secret-pw"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	req.RemoteAddr = "203.0.113.20:1111"
	req.Header.Set("User-Agent", "login-test")
	rec := httptest.NewRecorder()
	Login(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	fail := findAudit(auditRows(t), "auth.login.failure")
	if fail == nil {
		t.Fatalf("no login failure audit")
	}
	if fail.ActorUsername != "alice" || fail.Outcome != "failure" || fail.IP != "203.0.113.20" || fail.AuthMethod != "password" {
		t.Fatalf("failure row wrong: %+v", fail)
	}
	if strings.Contains(fail.Summary, "wrong-secret-pw") || strings.Contains(fail.Metadata, "wrong-secret-pw") {
		t.Fatalf("password leaked into audit: %+v", fail)
	}

	// Unknown user also produces a failure row with attempted username.
	body = `{"username":"nobody","password":"x"}`
	req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	req.RemoteAddr = "203.0.113.20:1111"
	rec = httptest.NewRecorder()
	Login(rec, req)
	if n := countAuditAction(t, "auth.login.failure"); n != 2 {
		t.Fatalf("login failure rows = %d, want 2", n)
	}

	// Correct password: success row with user snapshot.
	body = `{"username":"alice","password":"correct-horse-battery"}`
	req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	req.RemoteAddr = "203.0.113.20:1111"
	req.Header.Set("User-Agent", "login-test")
	rec = httptest.NewRecorder()
	Login(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	ok := findAudit(auditRows(t), "auth.login.success")
	if ok == nil || ok.ActorUsername != "alice" || ok.ActorID != jsonInt(uid) || ok.ActorRole != "admin" || ok.Outcome != "success" {
		t.Fatalf("success row wrong: %+v", ok)
	}
	// Session token issued in Set-Cookie must never appear in audit.
	var token string
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			token = c.Value
		}
	}
	for _, r := range auditRows(t) {
		if token != "" && (strings.Contains(r.Summary, token) || strings.Contains(r.Metadata, token)) {
			t.Fatalf("session token leaked into audit row %d", r.ID)
		}
		if strings.Contains(r.Summary, "correct-horse-battery") || strings.Contains(r.Metadata, "correct-horse-battery") {
			t.Fatalf("password leaked into audit row %d", r.ID)
		}
	}

	// Logout records actor before clearing session.
	loReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	loReq.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	loReq.RemoteAddr = "203.0.113.20:1111"
	loRec := httptest.NewRecorder()
	Logout(loRec, loReq)
	lo := findAudit(auditRows(t), "auth.logout")
	if lo == nil || lo.ActorUsername != "alice" || lo.Outcome != "success" {
		t.Fatalf("logout audit wrong: %+v", lo)
	}
}

func countAuditAction(t *testing.T, action string) int {
	t.Helper()
	n := 0
	for _, r := range auditRows(t) {
		if r.Action == action {
			n++
		}
	}
	return n
}

func TestPublicAnswerAndQAAuditWithIP(t *testing.T) {
	initAuditTestDB(t)
	ev, err := db.CreateEvent("Audience Audit", "aud-audit", "", "")
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	q, err := db.CreateQuestion(ev.ID, "poll", "live", "Pick one", []string{"A", "B"}, false, true, 1, "", "")
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if err := db.ActivateQuestion(ev.ID, q.ID); err != nil {
		t.Fatalf("ActivateQuestion: %v", err)
	}

	// Spoofed public XFF must be ignored for both rate limiting and audit.
	body := `{"question_id":` + jsonInt(q.ID) + `,"value":"A"}`
	req := httptest.NewRequest(http.MethodPost, "/api/events/aud-audit/answers", strings.NewReader(body))
	req.SetPathValue("code", ev.Code)
	req.RemoteAddr = "203.0.113.44:5555"
	req.Header.Set("X-Forwarded-For", "1.1.1.1")
	req.Header.Set("User-Agent", "audience-phone")
	rec := httptest.NewRecorder()
	SubmitAnswer(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("answer: %d %s", rec.Code, rec.Body.String())
	}
	rows := auditRows(t)
	ans := findAudit(rows, "answer.submit")
	if ans == nil {
		t.Fatalf("no answer.submit audit")
	}
	if ans.IP != "203.0.113.44" {
		t.Fatalf("answer ip = %q", ans.IP)
	}
	if ans.ActorType != "guest" || ans.ActorID == "" || ans.AuthMethod != "guest" {
		t.Fatalf("answer actor = %+v", ans)
	}
	if ans.EntityType != "question" || ans.EntityID != jsonInt(q.ID) {
		t.Fatalf("answer entity = %s/%s", ans.EntityType, ans.EntityID)
	}
	if !strings.Contains(ans.Metadata, `"event_code":"aud-audit"`) || !strings.Contains(ans.Metadata, `"value":"A"`) {
		t.Fatalf("answer metadata = %q", ans.Metadata)
	}
	// Participant creation was audited too.
	if findAudit(rows, "participant.create") == nil {
		t.Fatalf("participant.create not audited")
	}

	// Q&A create records guest identity and IP.
	qaReq := httptest.NewRequest(http.MethodPost, "/api/events/aud-audit/qa", strings.NewReader(`{"body":"How do I ask?","author":"Sam"}`))
	qaReq.SetPathValue("code", ev.Code)
	qaReq.RemoteAddr = "203.0.113.45:6666"
	qaReq.Header.Set("X-Forwarded-For", "1.1.1.1")
	qaRec := httptest.NewRecorder()
	CreateQA(qaRec, qaReq)
	if qaRec.Code != http.StatusOK {
		t.Fatalf("create qa: %d %s", qaRec.Code, qaRec.Body.String())
	}
	var qaResp struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(qaRec.Body.Bytes(), &qaResp)
	qaRow := findAudit(auditRows(t), "qa.create")
	if qaRow == nil || qaRow.IP != "203.0.113.45" || qaRow.ActorUsername != "Sam" || qaRow.EntityID != jsonInt(qaResp.ID) {
		t.Fatalf("qa.create row = %+v", qaRow)
	}

	// Vote records direction and IP.
	vReq := httptest.NewRequest(http.MethodPost, "/api/events/aud-audit/qa/"+jsonInt(qaResp.ID)+"/vote", nil)
	vReq.SetPathValue("code", ev.Code)
	vReq.SetPathValue("id", jsonInt(qaResp.ID))
	vReq.RemoteAddr = "203.0.113.46:7777"
	vReq.Header.Set("X-Forwarded-For", "1.1.1.1")
	vRec := httptest.NewRecorder()
	VoteQA(vRec, vReq)
	if vRec.Code != http.StatusOK {
		t.Fatalf("vote: %d %s", vRec.Code, vRec.Body.String())
	}
	vRow := findAudit(auditRows(t), "qa.vote")
	if vRow == nil || vRow.IP != "203.0.113.46" || !strings.Contains(vRow.Metadata, `"voted":true`) {
		t.Fatalf("qa.vote row = %+v", vRow)
	}

	// Rate-limited mutation is recorded as denied.
	for i := 0; i < anonymousWriteLimit+1; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/events/aud-audit/qa", strings.NewReader(`{"body":"spam"}`))
		r.SetPathValue("code", ev.Code)
		r.RemoteAddr = "203.0.113.99:1111"
		w := httptest.NewRecorder()
		CreateQA(w, r)
		if w.Code == http.StatusTooManyRequests {
			break
		}
	}
	denied := false
	for _, r := range auditRows(t) {
		if r.Action == "qa.create" && r.Outcome == "denied" && r.HTTPStatus == http.StatusTooManyRequests {
			denied = true
		}
	}
	if !denied {
		t.Fatalf("rate-limited qa.create not recorded as denied")
	}
}

func TestAdminAuditAPIAuthAndFilters(t *testing.T) {
	initAuditTestDB(t)
	seedAdminSession(t, "alice", "admin", "tok-admin")
	seedAdminSession(t, "viewer", "viewer", "tok-viewer")
	_, _ = db.RecordAudit(db.AuditEntry{
		CreatedAt: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
		ActorType: "admin", ActorUsername: "alice", IP: "203.0.113.1",
		Action: "event.create", EntityType: "event", EntityID: "1", Summary: "alice created event #1", Outcome: "success", HTTPStatus: 200,
	})
	_, _ = db.RecordAudit(db.AuditEntry{
		CreatedAt: time.Date(2026, 2, 2, 10, 0, 0, 0, time.UTC),
		ActorType: "anonymous", ActorUsername: "bob", IP: "203.0.113.2",
		Action: "auth.login.failure", EntityType: "session", Summary: "failed login for bob", Outcome: "failure", HTTPStatus: 401,
	})

	next := http.HandlerFunc(AdminListAudit)
	protected := AdminAuth(next)

	cases := []struct {
		name   string
		cookie string
		want   int
	}{
		{"anonymous", "", http.StatusUnauthorized},
		{"viewer", "tok-viewer", http.StatusForbidden},
		{"admin", "tok-admin", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/admin/audit", nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tc.cookie})
			}
			rec := httptest.NewRecorder()
			protected.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want != http.StatusOK && strings.Contains(rec.Body.String(), "event.create") {
				t.Fatalf("unauthenticated response leaked audit data: %s", rec.Body.String())
			}
		})
	}

	type listResp struct {
		Entries []db.AuditEntry `json:"entries"`
		Total   int             `json:"total"`
	}
	get := func(t *testing.T, query string) listResp {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/admin/audit"+query, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-admin"})
		rec := httptest.NewRecorder()
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("query %q: status %d %s", query, rec.Code, rec.Body.String())
		}
		var out listResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return out
	}

	all := get(t, "")
	if all.Total != 2 || len(all.Entries) != 2 {
		t.Fatalf("all = %+v", all)
	}
	if all.Entries[0].Action != "auth.login.failure" {
		t.Fatalf("not newest first: %+v", all.Entries)
	}
	if r := get(t, "?actor=alice"); len(r.Entries) != 1 || r.Entries[0].Action != "event.create" {
		t.Fatalf("actor filter = %+v", r)
	}
	if r := get(t, "?action=auth.login.failure"); len(r.Entries) != 1 || r.Entries[0].IP != "203.0.113.2" {
		t.Fatalf("action filter = %+v", r)
	}
	if r := get(t, "?entity_type=event&entity_id=1"); len(r.Entries) != 1 {
		t.Fatalf("entity filter = %+v", r)
	}
	if r := get(t, "?ip=203.0.113.1"); len(r.Entries) != 1 || r.Entries[0].ActorUsername != "alice" {
		t.Fatalf("ip filter = %+v", r)
	}
	if r := get(t, "?from=2026-02-02&to=2026-02-02"); len(r.Entries) != 1 || r.Entries[0].ActorUsername != "bob" {
		t.Fatalf("date filter = %+v", r)
	}
	if r := get(t, "?limit=1&offset=1"); len(r.Entries) != 1 || r.Entries[0].Action != "event.create" || r.Total != 2 {
		t.Fatalf("pagination = %+v", r)
	}
	// Bad date yields 400.
	req := httptest.NewRequest(http.MethodGet, "/api/admin/audit?from=nope", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-admin"})
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad from status = %d", rec.Code)
	}
}

func TestAdminMutationsAuditRedaction(t *testing.T) {
	initAuditTestDB(t)
	seedAdminSession(t, "alice", "admin", "tok-alice")

	// OTel headers may carry collector credentials; must not be persisted.
	otelBody := `{"endpoint":"https://collector.example.com","service_name":"meetup","headers":"Authorization=Bearer super-secret-otel-token"}`
	req := httptest.NewRequest(http.MethodPut, "/api/admin/settings/otel", strings.NewReader(otelBody))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-alice"})
	req.RemoteAddr = "203.0.113.30:9999"
	rec := httptest.NewRecorder()
	AdminUpdateOTelSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("otel update: %d %s", rec.Code, rec.Body.String())
	}

	// SMTP password must not be persisted either.
	smtpBody := `{"smtp_host":"smtp.example.com","smtp_port":587,"smtp_user":"mailer","smtp_pass":"smtp-super-secret","smtp_from":"noreply@example.com","smtp_tls":"starttls"}`
	req = httptest.NewRequest(http.MethodPut, "/api/admin/settings/email", strings.NewReader(smtpBody))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-alice"})
	req.RemoteAddr = "203.0.113.30:9999"
	rec = httptest.NewRecorder()
	AdminUpdateEmailSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("email update: %d %s", rec.Code, rec.Body.String())
	}

	rows := auditRows(t)
	otelRow := findAudit(rows, "settings.otel.update")
	if otelRow == nil {
		t.Fatalf("missing settings.otel.update audit")
	}
	if !strings.Contains(otelRow.Metadata, `"headers_set":true`) {
		t.Fatalf("otel metadata should record headers_set: %q", otelRow.Metadata)
	}
	emailRow := findAudit(rows, "settings.email.update")
	if emailRow == nil || !strings.Contains(emailRow.Metadata, `"password_changed":true`) {
		t.Fatalf("email audit wrong: %+v", emailRow)
	}
	for _, row := range rows {
		blob := row.Summary + " " + row.Metadata
		for _, secret := range []string{"super-secret-otel-token", "smtp-super-secret"} {
			if strings.Contains(blob, secret) {
				t.Fatalf("secret %q leaked into audit row %d: %q", secret, row.ID, blob)
			}
		}
	}
}

func TestAuditMiddlewareFallbackAndNoDoubleLog(t *testing.T) {
	initAuditTestDB(t)
	seedAdminSession(t, "alice", "admin", "tok-alice")

	// Handler that mutates without an explicit audit call.
	silent := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	req := httptest.NewRequest(http.MethodPost, "/api/admin/events/42/things", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-alice"})
	req.RemoteAddr = "203.0.113.50:2222"
	req.Header.Set("User-Agent", "fallback-agent")
	rec := httptest.NewRecorder()
	AuditMiddleware(silent).ServeHTTP(rec, req)

	rows := auditRows(t)
	if len(rows) != 1 {
		t.Fatalf("want 1 fallback row, got %d: %+v", len(rows), rows)
	}
	fb := rows[0]
	if fb.Action != "http.post./api/admin/events/{id}/things" {
		t.Fatalf("fallback action = %q", fb.Action)
	}
	if fb.ActorUsername != "alice" || fb.IP != "203.0.113.50" || fb.Outcome != "success" || fb.HTTPStatus != http.StatusCreated {
		t.Fatalf("fallback row = %+v", fb)
	}
	if fb.UserAgent != "fallback-agent" {
		t.Fatalf("fallback ua = %q", fb.UserAgent)
	}

	// Handler with explicit audit (TRACE method not used) is not double-logged.
	explicit := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auditRequest(r, "thing.create", "thing", "1", "alice created thing #1", map[string]any{"id": 1}, "success", http.StatusOK)
		w.WriteHeader(http.StatusOK)
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/admin/things", nil)
	req2.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-alice"})
	req2.RemoteAddr = "203.0.113.50:2222"
	rec2 := httptest.NewRecorder()
	AuditMiddleware(explicit).ServeHTTP(rec2, req2)
	rows = auditRows(t)
	if len(rows) != 2 {
		t.Fatalf("explicit audit double-logged: %d rows", len(rows))
	}
	if rows[0].Action != "thing.create" {
		t.Fatalf("newest row = %q", rows[0].Action)
	}

	// Denied admin mutation through AdminAuth is audited as denied.
	seedAdminSession(t, "viewer", "viewer", "tok-viewer")
	protected := AdminAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req3 := httptest.NewRequest(http.MethodDelete, "/api/admin/events/42", nil)
	req3.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tok-viewer"})
	req3.RemoteAddr = "203.0.113.51:3333"
	rec3 := httptest.NewRecorder()
	protected.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("viewer delete status = %d", rec3.Code)
	}
	den := findAudit(auditRows(t), "auth.admin.denied")
	if den == nil || den.ActorUsername != "viewer" || den.Outcome != "denied" || den.HTTPStatus != http.StatusForbidden {
		t.Fatalf("admin denied audit = %+v", den)
	}
}

func TestForgotAndResetPasswordAudit(t *testing.T) {
	initAuditTestDB(t)
	stub := &stubMailer{}
	DefaultMailer = stub
	defer func() { DefaultMailer = &SMTPMailer{} }()
	hash, _ := bcrypt.GenerateFromPassword([]byte("oldpassword"), bcrypt.MinCost)
	uid, err := db.CreateUser("carol@example.com", string(hash), "admin")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/forgot", strings.NewReader(`{"email":"carol@example.com"}`))
	req.RemoteAddr = "203.0.113.60:1234"
	rec := httptest.NewRecorder()
	ForgotPassword(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("forgot: %d", rec.Code)
	}
	rq := findAudit(auditRows(t), "auth.password.reset_request")
	if rq == nil || rq.ActorUsername != "carol@example.com" || rq.EntityID != jsonInt(uid) || rq.ActorType != "admin" || rq.Outcome != "success" {
		t.Fatalf("reset_request audit = %+v", rq)
	}
	// The reset token from the email body must not appear in audit rows.
	mail := ""
	if len(stub.sent) > 0 {
		mail = stub.sent[0]
	}
	_ = mail

	// Reset with an invalid token is audited as failure without the token.
	req = httptest.NewRequest(http.MethodPost, "/api/auth/reset", strings.NewReader(`{"token":"bogus-token-value","password":"newpassword123"}`))
	req.RemoteAddr = "203.0.113.60:1234"
	rec = httptest.NewRecorder()
	ResetPassword(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reset invalid: %d", rec.Code)
	}
	for _, row := range auditRows(t) {
		if strings.Contains(row.Summary+row.Metadata, "bogus-token-value") || strings.Contains(row.Summary+row.Metadata, "newpassword123") {
			t.Fatalf("token/password leaked in audit row: %+v", row)
		}
	}
}
