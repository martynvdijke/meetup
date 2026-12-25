package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"meetup/db"
)

const mcpTestToken = "test-mcp-operator-token"

// ── Fixture ──

type mcpFixture struct {
	event1    *db.Event
	event2    *db.Event
	pollQ     *db.Question
	openQ     *db.Question
	feedbackQ *db.Question
	qaOK      *db.QAQuestion
	qaPending *db.QAQuestion
	qaHidden  *db.QAQuestion
	pres1     *db.Presentation
	pres2     *db.Presentation
	secrets   []string
}

func mcpNewFixture(t *testing.T) *mcpFixture {
	t.Helper()
	if err := db.Init(filepath.Join(t.TempDir(), "mcp-test.db")); err != nil {
		t.Fatalf("db.Init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	// Credentials and identities that must never show up in tool output.
	adminID, err := db.CreateUser("operator", "hash-password-secret", "admin")
	must(err, "create user")
	must(db.CreateSession("session-token-secret", adminID, time.Now().Add(time.Hour)), "create session")

	ev1, err := db.CreateEvent("Demo Night", "demo-night-abc1", "First meetup", "2026-12-01")
	must(err, "create event 1")
	ev2, err := db.CreateEvent("Second Meetup", "second-meetup-xyz2", "Later", "2027-01-15")
	must(err, "create event 2")
	ev2, err = db.UpdateEvent(ev2.ID, map[string]any{"status": "closed", "feedback_open": true})
	must(err, "update event 2")

	poll, err := db.CreateQuestion(ev1.ID, "poll", "live", "Best backend language?", []string{"Go", "Rust"}, false, true, 1, "", "")
	must(err, "create poll")
	must(db.ActivateQuestion(ev1.ID, poll.ID), "activate poll")
	poll, err = db.GetQuestion(poll.ID)
	must(err, "reload poll")

	open, err := db.CreateQuestion(ev1.ID, "open", "live", "What should we cover next?", nil, false, false, 2, "", "")
	must(err, "create open question")

	fb, err := db.CreateQuestion(ev1.ID, "rating", "feedback", "Rate the venue", []string{"1", "2", "3", "4", "5"}, true, false, 1, "", "")
	must(err, "create feedback question")

	p1, err := db.GetOrCreateParticipant("participant-token-secret-1", ev1.ID)
	must(err, "participant 1")
	p2, err := db.GetOrCreateParticipant("participant-token-secret-2", ev1.ID)
	must(err, "participant 2")
	must(db.UpsertAnswer(poll.ID, p1, "Go"), "answer poll p1")
	must(db.UpsertAnswer(poll.ID, p2, "Rust"), "answer poll p2")
	must(db.UpsertAnswer(open.ID, p1, "Testing tips"), "answer open p1")
	must(db.UpsertAnswer(fb.ID, p1, "5"), "answer feedback p1")

	qaOK, err := db.CreateQA(ev1.ID, "Will slides be shared?", "Alice")
	must(err, "create qa approved")
	must(db.UpdateQAStatus(qaOK.ID, "approved"), "approve qa")
	qaPending, err := db.CreateQA(ev1.ID, "Is there parking?", "")
	must(err, "create qa pending")
	qaHidden, err := db.CreateQA(ev1.ID, "Buy cheap tickets", "Bob")
	must(err, "create qa hidden")
	must(db.UpdateQAStatus(qaHidden.ID, "hidden"), "hide qa")
	_, _, err = db.ToggleVote(qaOK.ID, p1)
	must(err, "vote qa p1")
	_, _, err = db.ToggleVote(qaOK.ID, p2)
	must(err, "vote qa p2")

	pres1, err := db.CreatePresentation(ev1.ID, "Opening Keynote", "Alice", "keynote.pdf", 2048)
	must(err, "create presentation 1")
	pres2, err := db.CreatePresentation(ev1.ID, "Closing Notes", "Bob", "closing.pdf", 1024)
	must(err, "create presentation 2")

	return &mcpFixture{
		event1:    ev1,
		event2:    ev2,
		pollQ:     poll,
		openQ:     open,
		feedbackQ: fb,
		qaOK:      qaOK,
		qaPending: qaPending,
		qaHidden:  qaHidden,
		pres1:     pres1,
		pres2:     pres2,
		secrets: []string{
			"hash-password-secret",
			"session-token-secret",
			"participant-token-secret",
			"operator",
			"password_hash",
			`"token"`,
			"smtp_pass",
		},
	}
}

// ── HTTP helpers ──

func mcpTestMux(t *testing.T, token string) http.Handler {
	t.Helper()
	t.Setenv(mcpTokenEnv, token)
	mux := http.NewServeMux()
	mux.Handle("/api/mcp", MCPAuth(http.HandlerFunc(MCP)))
	return mux
}

func mcpReq(h http.Handler, method, auth, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mcpPost(h http.Handler, body string) *httptest.ResponseRecorder {
	return mcpReq(h, http.MethodPost, "Bearer "+mcpTestToken, body)
}

type mcpTestEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func mcpDecodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) mcpTestEnvelope {
	t.Helper()
	var env mcpTestEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON-RPC envelope (status %d, body %q): %v", rec.Code, rec.Body.String(), err)
	}
	return env
}

type mcpToolOutput struct {
	Structured map[string]any
	IsError    bool
	Text       string
	Raw        string
}

func mcpInvokeTool(t *testing.T, h http.Handler, name string, args any) mcpToolOutput {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal tool call: %v", err)
	}
	rec := mcpPost(h, string(b))
	if rec.Code != http.StatusOK {
		t.Fatalf("tool %s: expected HTTP 200, got %d: %s", name, rec.Code, rec.Body.String())
	}
	env := mcpDecodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("tool %s: unexpected RPC error %+v", name, env.Error)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent map[string]any `json:"structuredContent"`
		IsError           bool           `json:"isError"`
	}
	if err := json.Unmarshal(env.Result, &result); err != nil {
		t.Fatalf("tool %s: invalid result: %v (%s)", name, err, string(env.Result))
	}
	text := ""
	if len(result.Content) > 0 {
		if result.Content[0].Type != "text" {
			t.Errorf("tool %s: content type = %q, want text", name, result.Content[0].Type)
		}
		text = result.Content[0].Text
	}
	return mcpToolOutput{
		Structured: result.StructuredContent,
		IsError:    result.IsError,
		Text:       text,
		Raw:        string(env.Result),
	}
}

func mcpOKTool(t *testing.T, h http.Handler, name string, args any) map[string]any {
	t.Helper()
	out := mcpInvokeTool(t, h, name, args)
	if out.IsError {
		t.Fatalf("tool %s returned error: %s", name, out.Text)
	}
	if out.Structured == nil {
		t.Fatalf("tool %s: missing structuredContent", name)
	}
	return out.Structured
}

func mcpErrTool(t *testing.T, h http.Handler, name string, args any) string {
	t.Helper()
	out := mcpInvokeTool(t, h, name, args)
	if !out.IsError {
		t.Fatalf("tool %s: expected isError true, got %s", name, out.Text)
	}
	if out.Structured != nil {
		t.Errorf("tool %s: error result should not carry structuredContent", name)
	}
	return out.Text
}

func mcpObjects(t *testing.T, v any) []map[string]any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("expected array, got %T (%v)", v, v)
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("expected object item, got %T", item)
		}
		out = append(out, m)
	}
	return out
}

func mcpInt(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return -1
}

func mcpAssertNoSecrets(t *testing.T, fx *mcpFixture, payload string) {
	t.Helper()
	for _, secret := range fx.secrets {
		if strings.Contains(payload, secret) {
			t.Errorf("tool output leaked sensitive value %q: %s", secret, payload)
		}
	}
}

// ── Auth tests ──

func TestMCPAuthRejectsMissingInvalidAndDisabledToken(t *testing.T) {
	mcpNewFixture(t)
	h := mcpTestMux(t, mcpTestToken)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	unauthCases := []struct {
		name string
		auth string
	}{
		{"missing header", ""},
		{"wrong token", "Bearer not-the-token"},
		{"empty bearer", "Bearer "},
		{"bare token", mcpTestToken},
		{"basic scheme", "Basic dXNlcjpwYXNz"},
		{"token as prefix", "Bearer " + mcpTestToken + "-extra"},
		{"token truncated", "Bearer " + mcpTestToken[:len(mcpTestToken)-1]},
	}
	for _, tc := range unauthCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := mcpReq(h, http.MethodPost, tc.auth, body)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			env := mcpDecodeEnvelope(t, rec)
			if env.Error == nil || env.Error.Code != -32001 {
				t.Errorf("expected JSON-RPC error -32001, got %+v", env.Error)
			}
		})
	}

	// A cookie session (even a real one) must never authenticate /api/mcp.
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "session-token-secret"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only request: expected 401, got %d", rec.Code)
	}

	// Valid bearer token succeeds without any cookie and sets no cookie.
	rec = mcpPost(h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if cookies := rec.Header().Values("Set-Cookie"); len(cookies) != 0 {
		t.Errorf("unexpected Set-Cookie headers: %v", cookies)
	}
	if env := mcpDecodeEnvelope(t, rec); env.Error != nil {
		t.Errorf("valid token: unexpected RPC error %+v", env.Error)
	}

	// A valid cookie alongside a valid bearer token does not change anything
	// and is never required.
	req = httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "session-token-secret"})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer + cookie: expected 200, got %d", rec.Code)
	}

	// An empty MEETUP_MCP_TOKEN disables the endpoint, even for the old value.
	t.Setenv(mcpTokenEnv, "")
	rec = mcpReq(h, http.MethodPost, "Bearer "+mcpTestToken, body)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled token: expected 401, got %d", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("disabled token: WWW-Authenticate = %q, want Bearer", got)
	}
}

func TestMCPPostOnlyReturns405WithAllow(t *testing.T) {
	mcpNewFixture(t)
	h := mcpTestMux(t, mcpTestToken)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			rec := mcpReq(h, method, "Bearer "+mcpTestToken, "")
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s: expected 405, got %d (%s)", method, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Allow"); got != "POST" {
				t.Errorf("%s: Allow = %q, want POST", method, got)
			}
			if method == http.MethodHead {
				return
			}
			env := mcpDecodeEnvelope(t, rec)
			if env.Error == nil || env.Error.Code != -32600 {
				t.Errorf("%s: expected JSON-RPC error -32600, got %+v", method, env.Error)
			}
		})
	}
}

// ── Protocol lifecycle and error handling ──

func TestMCPLifecycleNegotiationAndToolsList(t *testing.T) {
	mcpNewFixture(t)
	h := mcpTestMux(t, mcpTestToken)

	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		t.Run("initialize/"+version, func(t *testing.T) {
			rec := mcpPost(h, `{"jsonrpc":"2.0","id":"req-1","method":"initialize","params":{"protocolVersion":"`+version+`","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("MCP-Protocol-Version"); got != version {
				t.Errorf("MCP-Protocol-Version = %q, want %q", got, version)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			env := mcpDecodeEnvelope(t, rec)
			if env.JSONRPC != "2.0" || env.Error != nil {
				t.Fatalf("unexpected envelope: %s", rec.Body.String())
			}
			if string(env.ID) != `"req-1"` {
				t.Errorf("id = %s, want \"req-1\"", env.ID)
			}
			var init struct {
				ProtocolVersion string `json:"protocolVersion"`
				Capabilities    struct {
					Tools struct {
						ListChanged *bool `json:"listChanged"`
					} `json:"tools"`
				} `json:"capabilities"`
				ServerInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"serverInfo"`
				Instructions string `json:"instructions"`
			}
			if err := json.Unmarshal(env.Result, &init); err != nil {
				t.Fatalf("decode initialize: %v", err)
			}
			if init.ProtocolVersion != version {
				t.Errorf("protocolVersion = %q, want %q", init.ProtocolVersion, version)
			}
			if init.ServerInfo.Name != "meetup" || init.ServerInfo.Version != "1.0.0" {
				t.Errorf("serverInfo = %+v, want meetup 1.0.0", init.ServerInfo)
			}
			if init.Capabilities.Tools.ListChanged == nil || *init.Capabilities.Tools.ListChanged {
				t.Errorf("tools.listChanged = %v, want false", init.Capabilities.Tools.ListChanged)
			}
			if init.Instructions == "" {
				t.Error("expected non-empty instructions")
			}
		})
	}

	// Unsupported or missing protocolVersion falls back to the default.
	for _, params := range []string{`{"protocolVersion":"1999-01-01"}`, `{}`} {
		rec := mcpPost(h, `{"jsonrpc":"2.0","id":2,"method":"initialize","params":`+params+`}`)
		env := mcpDecodeEnvelope(t, rec)
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(env.Result, &init); err != nil {
			t.Fatalf("decode initialize: %v", err)
		}
		if init.ProtocolVersion != mcpDefaultProtocol {
			t.Errorf("fallback protocolVersion = %q, want %q", init.ProtocolVersion, mcpDefaultProtocol)
		}
		if got := rec.Header().Get("MCP-Protocol-Version"); got != mcpDefaultProtocol {
			t.Errorf("fallback header = %q, want %q", got, mcpDefaultProtocol)
		}
	}

	// Notifications have no id and get 202 with an empty body.
	for _, notif := range []string{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`} {
		rec := mcpPost(h, notif)
		if rec.Code != http.StatusAccepted {
			t.Errorf("notification: expected 202, got %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("notification: expected empty body, got %q", rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("notification Cache-Control = %q, want no-store", got)
		}
		if got := rec.Header().Get("MCP-Protocol-Version"); got != mcpDefaultProtocol {
			t.Errorf("notification MCP-Protocol-Version = %q, want %q", got, mcpDefaultProtocol)
		}
	}

	// ping
	rec := mcpPost(h, `{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	env := mcpDecodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("ping RPC error: %+v", env.Error)
	}
	if strings.TrimSpace(string(env.Result)) != "{}" {
		t.Errorf("ping result = %s, want {}", env.Result)
	}

	// A supported MCP-Protocol-Version request header is echoed on later calls.
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if got := rec2.Header().Get("MCP-Protocol-Version"); got != "2025-06-18" {
		t.Errorf("echoed MCP-Protocol-Version = %q, want 2025-06-18", got)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	req.Header.Set("MCP-Protocol-Version", "not-a-version")
	rec2 = httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if got := rec2.Header().Get("MCP-Protocol-Version"); got != mcpDefaultProtocol {
		t.Errorf("invalid request version: header = %q, want %q", got, mcpDefaultProtocol)
	}

	// tools/list
	rec = mcpPost(h, `{"jsonrpc":"2.0","id":6,"method":"tools/list"}`)
	env = mcpDecodeEnvelope(t, rec)
	if env.Error != nil {
		t.Fatalf("tools/list RPC error: %+v", env.Error)
	}
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(env.Result, &list); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	wantNames := []string{
		"list_events", "get_event", "get_event_stats", "list_questions", "list_qa", "list_presentations",
		"create_event", "update_event", "delete_event",
		"create_question", "update_question", "delete_question", "upload_question_media", "activate_question", "close_question",
		"update_qa", "delete_qa",
		"upload_presentation", "delete_presentation",
		"update_settings",
	}
	if len(list.Tools) != len(wantNames) {
		t.Errorf("tools/list returned %d tools, want %d", len(list.Tools), len(wantNames))
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %s has empty description", tool.Name)
		}
		if tool.InputSchema["type"] != "object" {
			t.Errorf("tool %s schema type = %v, want object", tool.Name, tool.InputSchema["type"])
		}
		if tool.InputSchema["additionalProperties"] != false {
			t.Errorf("tool %s schema additionalProperties = %v, want false", tool.Name, tool.InputSchema["additionalProperties"])
		}
		for _, forbidden := range []string{"smtp", "email", "password", "otel", "secret", "token", "vote", "answer", "submit", "test"} {
			if strings.Contains(tool.Name, forbidden) {
				t.Errorf("tool %s exposes a forbidden capability", tool.Name)
			}
		}
	}
	for _, want := range wantNames {
		if !names[want] {
			t.Errorf("tools/list missing %s", want)
		}
	}
}

func TestMCPProtocolErrors(t *testing.T) {
	mcpNewFixture(t)
	h := mcpTestMux(t, mcpTestToken)

	t.Run("malformed json", func(t *testing.T) {
		rec := mcpPost(h, `{not-json`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
		env := mcpDecodeEnvelope(t, rec)
		if env.Error == nil || env.Error.Code != -32700 {
			t.Errorf("expected -32700, got %+v", env.Error)
		}
		if string(env.ID) != "null" {
			t.Errorf("id = %s, want null", env.ID)
		}
	})
	t.Run("empty body", func(t *testing.T) {
		rec := mcpPost(h, ``)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
		if env := mcpDecodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32700 {
			t.Errorf("expected -32700, got %+v", env.Error)
		}
	})
	t.Run("bad jsonrpc version", func(t *testing.T) {
		rec := mcpPost(h, `{"jsonrpc":"1.0","id":1,"method":"ping"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
		env := mcpDecodeEnvelope(t, rec)
		if env.Error == nil || env.Error.Code != -32600 {
			t.Errorf("expected -32600, got %+v", env.Error)
		}
		if string(env.ID) != "1" {
			t.Errorf("id = %s, want 1", env.ID)
		}
	})
	t.Run("missing method", func(t *testing.T) {
		rec := mcpPost(h, `{"jsonrpc":"2.0","id":1}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d", rec.Code)
		}
		if env := mcpDecodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32600 {
			t.Errorf("expected -32600, got %+v", env.Error)
		}
	})
	t.Run("batches rejected", func(t *testing.T) {
		for _, body := range []string{`[]`, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`} {
			rec := mcpPost(h, body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("batch: expected 400, got %d", rec.Code)
			}
			env := mcpDecodeEnvelope(t, rec)
			if env.Error == nil || env.Error.Code != -32600 || !strings.Contains(env.Error.Message, "batch") {
				t.Errorf("batch: expected -32600, got %+v", env.Error)
			}
		}
	})
	t.Run("body over 4MiB", func(t *testing.T) {
		big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"pad":"` + strings.Repeat("a", mcpMaxRequestBody+16) + `"}}`
		rec := mcpPost(h, big)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413, got %d", rec.Code)
		}
		env := mcpDecodeEnvelope(t, rec)
		if env.Error == nil || env.Error.Code != -32600 {
			t.Errorf("expected -32600, got %+v", env.Error)
		}
	})
	t.Run("unknown method", func(t *testing.T) {
		rec := mcpPost(h, `{"jsonrpc":"2.0","id":4,"method":"does/not/exist"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if env := mcpDecodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32601 {
			t.Errorf("expected -32601, got %+v", env.Error)
		}
	})
	t.Run("unknown notification is accepted", func(t *testing.T) {
		rec := mcpPost(h, `{"jsonrpc":"2.0","method":"notifications/whatever"}`)
		if rec.Code != http.StatusAccepted {
			t.Errorf("expected 202, got %d", rec.Code)
		}
	})
	t.Run("unknown tool", func(t *testing.T) {
		rec := mcpPost(h, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope"}}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if env := mcpDecodeEnvelope(t, rec); env.Error == nil || env.Error.Code != -32602 {
			t.Errorf("expected -32602, got %+v", env.Error)
		}
	})
	t.Run("tools/call without name or params", func(t *testing.T) {
		for _, body := range []string{
			`{"jsonrpc":"2.0","id":6,"method":"tools/call"}`,
			`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{}}`,
			`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":""}}`,
		} {
			rec := mcpPost(h, body)
			env := mcpDecodeEnvelope(t, rec)
			if env.Error == nil || env.Error.Code != -32602 {
				t.Errorf("body %s: expected -32602, got %+v", body, env.Error)
			}
		}
	})
	t.Run("malformed tool arguments become tool errors", func(t *testing.T) {
		cases := []struct {
			tool string
			args any
		}{
			{"list_events", "bad"},
			{"list_events", []int{1, 2}},
			{"list_events", map[string]any{"limit": "lots"}},
			{"list_events", map[string]any{"offset": 1.5}},
			{"get_event", map[string]any{"id": "x"}},
			{"list_questions", map[string]any{"include_feedback": "yes"}},
		}
		for _, tc := range cases {
			payload := map[string]any{
				"jsonrpc": "2.0",
				"id":      7,
				"method":  "tools/call",
				"params":  map[string]any{"name": tc.tool, "arguments": tc.args},
			}
			b, _ := json.Marshal(payload)
			rec := mcpPost(h, string(b))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s args %v: expected 200, got %d", tc.tool, tc.args, rec.Code)
			}
			env := mcpDecodeEnvelope(t, rec)
			if env.Error != nil {
				t.Fatalf("%s args %v: malformed arguments should be a tool error, got RPC error %+v", tc.tool, tc.args, env.Error)
			}
			out := mcpInvokeTool(t, h, tc.tool, tc.args)
			if !out.IsError || !strings.Contains(out.Text, "invalid tool arguments") {
				t.Errorf("%s args %v: expected invalid-tool-arguments error, got isError=%v text=%q", tc.tool, tc.args, out.IsError, out.Text)
			}
		}
	})
}

// ── Tool behaviour ──

func TestMCPToolsReadData(t *testing.T) {
	fx := mcpNewFixture(t)
	h := mcpTestMux(t, mcpTestToken)

	// list_events
	out := mcpOKTool(t, h, "list_events", map[string]any{})
	mcpAssertNoSecrets(t, fx, mcpInvokeTool(t, h, "list_events", map[string]any{}).Raw)
	if mcpInt(out["count"]) != 2 || mcpInt(out["total"]) != 2 || mcpInt(out["limit"]) != mcpDefaultListLimit || mcpInt(out["offset"]) != 0 {
		t.Errorf("list_events envelope counters = %+v", out)
	}
	events := mcpObjects(t, out["events"])
	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}
	if events[0]["code"] != "second-meetup-xyz2" {
		t.Errorf("expected newest event first, got %v", events[0]["code"])
	}
	e1 := events[1]
	if e1["id"] != float64(fx.event1.ID) || e1["code"] != "demo-night-abc1" || e1["name"] != "Demo Night" ||
		e1["description"] != "First meetup" || e1["event_date"] != "2026-12-01" || e1["status"] != "open" ||
		e1["feedback_open"] != false || mcpInt(e1["question_count"]) != 3 || mcpInt(e1["pending_qa_count"]) != 1 {
		t.Errorf("unexpected event1 payload: %+v", e1)
	}
	if created, _ := e1["created_at"].(string); created == "" {
		t.Error("expected created_at on event")
	}
	e2 := events[0]
	if e2["status"] != "closed" || e2["feedback_open"] != true {
		t.Errorf("unexpected event2 payload: %+v", e2)
	}

	out = mcpOKTool(t, h, "list_events", map[string]any{"status": "closed"})
	if got := mcpObjects(t, out["events"]); len(got) != 1 || got[0]["code"] != "second-meetup-xyz2" {
		t.Errorf("status=closed: %+v", out)
	}
	out = mcpOKTool(t, h, "list_events", map[string]any{"status": "live"})
	if got := mcpObjects(t, out["events"]); len(got) != 0 || mcpInt(out["total"]) != 0 || mcpInt(out["count"]) != 0 {
		t.Errorf("status=live: %+v", out)
	}
	// invalid status is a tool error
	if msg := mcpErrTool(t, h, "list_events", map[string]any{"status": "bogus"}); !strings.Contains(msg, "status must be") {
		t.Errorf("invalid status error = %q", msg)
	}
	// pagination and clamping
	out = mcpOKTool(t, h, "list_events", map[string]any{"limit": 1})
	if got := mcpObjects(t, out["events"]); len(got) != 1 || mcpInt(out["total"]) != 2 || mcpInt(out["limit"]) != 1 || got[0]["code"] != "second-meetup-xyz2" {
		t.Errorf("limit=1: %+v", out)
	}
	out = mcpOKTool(t, h, "list_events", map[string]any{"limit": 1, "offset": 1})
	if got := mcpObjects(t, out["events"]); len(got) != 1 || mcpInt(out["offset"]) != 1 || got[0]["code"] != "demo-night-abc1" {
		t.Errorf("limit=1 offset=1: %+v", out)
	}
	out = mcpOKTool(t, h, "list_events", map[string]any{"offset": 10})
	if got := mcpObjects(t, out["events"]); len(got) != 0 || mcpInt(out["total"]) != 2 || mcpInt(out["count"]) != 0 {
		t.Errorf("offset=10: %+v", out)
	}
	out = mcpOKTool(t, h, "list_events", map[string]any{"limit": 100000, "offset": -5})
	if mcpInt(out["limit"]) != mcpMaxListLimit || mcpInt(out["offset"]) != 0 {
		t.Errorf("clamped limit/offset = %v/%v, want %d/0", out["limit"], out["offset"], mcpMaxListLimit)
	}
	out = mcpOKTool(t, h, "list_events", map[string]any{"limit": 0})
	if mcpInt(out["limit"]) != mcpDefaultListLimit {
		t.Errorf("limit=0 -> %v, want default %d", out["limit"], mcpDefaultListLimit)
	}

	// get_event by code and by id
	for _, args := range []map[string]any{{"code": "demo-night-abc1"}, {"id": fx.event1.ID}} {
		out = mcpOKTool(t, h, "get_event", args)
		ev, _ := out["event"].(map[string]any)
		if ev == nil || ev["code"] != "demo-night-abc1" || ev["name"] != "Demo Night" || mcpInt(ev["question_count"]) != 3 {
			t.Errorf("get_event(%v) = %+v", args, out)
		}
	}
	if msg := mcpErrTool(t, h, "get_event", map[string]any{}); !strings.Contains(msg, "provide either id or code") {
		t.Errorf("missing identifier error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "get_event", map[string]any{"code": "nope"}); !strings.Contains(msg, "not found") {
		t.Errorf("unknown code error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "get_event", map[string]any{"id": 999999}); !strings.Contains(msg, "not found") {
		t.Errorf("unknown id error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "get_event", map[string]any{"id": -1}); !strings.Contains(msg, "provide either id or code") && !strings.Contains(msg, "positive") {
		t.Errorf("negative id error = %q", msg)
	}

	// get_event_stats
	statsOut := mcpInvokeTool(t, h, "get_event_stats", map[string]any{"code": "demo-night-abc1"})
	mcpAssertNoSecrets(t, fx, statsOut.Raw)
	if statsOut.IsError {
		t.Fatalf("get_event_stats error: %s", statsOut.Text)
	}
	out = statsOut.Structured
	summary, _ := out["summary"].(map[string]any)
	if summary == nil {
		t.Fatalf("missing summary: %+v", out)
	}
	if mcpInt(summary["participants"]) != 2 || mcpInt(summary["answered"]) != 2 || mcpInt(summary["answers"]) != 4 ||
		mcpInt(summary["questions"]) != 3 || mcpInt(summary["qa"]) != 3 || mcpInt(summary["votes"]) != 2 ||
		mcpInt(summary["feedback_answered"]) != 1 {
		t.Errorf("unexpected summary counters: %+v", summary)
	}
	if summary["response_rate"] != float64(100) || summary["feedback_rate"] != float64(50) {
		t.Errorf("unexpected rates: response=%v feedback=%v", summary["response_rate"], summary["feedback_rate"])
	}
	qs := mcpObjects(t, out["questions"])
	if len(qs) != 2 {
		t.Fatalf("expected 2 non-feedback questions, got %d", len(qs))
	}
	poll := qs[0]
	if poll["kind"] != "poll" || poll["mode"] != "live" || poll["status"] != "live" || poll["prompt"] != "Best backend language?" ||
		poll["show_results"] != true || poll["is_feedback"] != false || mcpInt(poll["total"]) != 2 || mcpInt(poll["respondents"]) != 2 {
		t.Errorf("unexpected poll payload: %+v", poll)
	}
	pollOpts, _ := poll["options"].([]any)
	if len(pollOpts) != 2 || pollOpts[0] != "Go" || pollOpts[1] != "Rust" {
		t.Errorf("unexpected poll options: %v", poll["options"])
	}
	pollResults := mcpObjects(t, poll["results"])
	if len(pollResults) != 2 || pollResults[0]["label"] != "Go" || mcpInt(pollResults[0]["count"]) != 1 ||
		pollResults[1]["label"] != "Rust" || mcpInt(pollResults[1]["count"]) != 1 {
		t.Errorf("unexpected poll results: %+v", pollResults)
	}
	open := qs[1]
	if open["kind"] != "open" || open["status"] != "draft" || mcpInt(open["total"]) != 1 || mcpInt(open["respondents"]) != 1 {
		t.Errorf("unexpected open question: %+v", open)
	}
	openResults := mcpObjects(t, open["results"])
	if len(openResults) != 1 || openResults[0]["label"] != "Testing tips" || mcpInt(openResults[0]["count"]) != 1 {
		t.Errorf("unexpected open results: %+v", openResults)
	}
	fbQ := mcpObjects(t, out["feedback"])
	if len(fbQ) != 1 || fbQ[0]["kind"] != "rating" || fbQ[0]["is_feedback"] != true || fbQ[0]["prompt"] != "Rate the venue" ||
		mcpInt(fbQ[0]["total"]) != 1 || mcpInt(fbQ[0]["respondents"]) != 1 {
		t.Errorf("unexpected feedback question: %+v", fbQ)
	}
	fbResults := mcpObjects(t, fbQ[0]["results"])
	if len(fbResults) != 5 || fbResults[4]["label"] != "5" || mcpInt(fbResults[4]["count"]) != 1 || mcpInt(fbResults[0]["count"]) != 0 {
		t.Errorf("unexpected feedback results: %+v", fbResults)
	}

	// get_event_stats for an event with no activity yields zeroed counters.
	out = mcpOKTool(t, h, "get_event_stats", map[string]any{"code": "second-meetup-xyz2"})
	zero := out["summary"].(map[string]any)
	if mcpInt(zero["participants"]) != 0 || mcpInt(zero["answers"]) != 0 || zero["response_rate"] != float64(0) {
		t.Errorf("expected zero summary for empty event, got %+v", zero)
	}
	if got := mcpObjects(t, out["questions"]); len(got) != 0 {
		t.Errorf("expected no questions for empty event, got %d", len(got))
	}
	if got := mcpObjects(t, out["feedback"]); len(got) != 0 {
		t.Errorf("expected no feedback for empty event, got %d", len(got))
	}

	// list_questions
	qOut := mcpInvokeTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1"})
	mcpAssertNoSecrets(t, fx, qOut.Raw)
	if qOut.IsError {
		t.Fatalf("list_questions error: %s", qOut.Text)
	}
	out = qOut.Structured
	if mcpInt(out["count"]) != 2 || mcpInt(out["total"]) != 2 {
		t.Errorf("list_questions default = %+v", out)
	}
	qs = mcpObjects(t, out["questions"])
	if len(qs) != 2 || qs[0]["id"] != float64(fx.pollQ.ID) || qs[1]["id"] != float64(fx.openQ.ID) {
		t.Errorf("unexpected default question ids: %+v", qs)
	}
	out = mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "include_feedback": true})
	qs = mcpObjects(t, out["questions"])
	if mcpInt(out["count"]) != 3 || len(qs) != 3 || qs[2]["is_feedback"] != true || qs[2]["id"] != float64(fx.feedbackQ.ID) {
		t.Errorf("include_feedback: %+v", out)
	}
	out = mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "status": "live"})
	qs = mcpObjects(t, out["questions"])
	if len(qs) != 1 || qs[0]["id"] != float64(fx.pollQ.ID) {
		t.Errorf("status=live: %+v", out)
	}
	out = mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "status": "draft"})
	qs = mcpObjects(t, out["questions"])
	if len(qs) != 1 || qs[0]["id"] != float64(fx.openQ.ID) {
		t.Errorf("status=draft: %+v", out)
	}
	out = mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "status": "closed"})
	if mcpInt(out["count"]) != 0 || mcpInt(out["total"]) != 0 {
		t.Errorf("status=closed: %+v", out)
	}
	if msg := mcpErrTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "status": "bogus"}); !strings.Contains(msg, "status must be") {
		t.Errorf("invalid question status error = %q", msg)
	}
	out = mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "limit": 1, "offset": 1})
	qs = mcpObjects(t, out["questions"])
	if len(qs) != 1 || mcpInt(out["total"]) != 2 || qs[0]["id"] != float64(fx.openQ.ID) {
		t.Errorf("list_questions pagination: %+v", out)
	}
	out = mcpOKTool(t, h, "list_questions", map[string]any{"code": "second-meetup-xyz2"})
	if mcpInt(out["count"]) != 0 || mcpInt(out["total"]) != 0 {
		t.Errorf("expected no questions for second event: %+v", out)
	}
	if msg := mcpErrTool(t, h, "list_questions", map[string]any{}); !strings.Contains(msg, "provide either id or code") {
		t.Errorf("list_questions missing event error = %q", msg)
	}

	// list_qa
	qaOut := mcpInvokeTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1"})
	mcpAssertNoSecrets(t, fx, qaOut.Raw)
	if qaOut.IsError {
		t.Fatalf("list_qa error: %s", qaOut.Text)
	}
	out = qaOut.Structured
	if mcpInt(out["count"]) != 3 || mcpInt(out["total"]) != 3 {
		t.Errorf("list_qa default counters: %+v", out)
	}
	qas := mcpObjects(t, out["qa"])
	if len(qas) != 3 {
		t.Fatalf("expected 3 qa rows, got %d", len(qas))
	}
	if qas[0]["id"] != float64(fx.qaOK.ID) || qas[0]["body"] != "Will slides be shared?" || qas[0]["author"] != "Alice" ||
		qas[0]["status"] != "approved" || mcpInt(qas[0]["votes"]) != 2 {
		t.Errorf("unexpected top qa: %+v", qas[0])
	}
	if _, hasVoted := qas[0]["voted"]; hasVoted {
		t.Errorf("qa payload must not include per-participant voted flag: %+v", qas[0])
	}
	statuses := map[string]bool{}
	for _, qa := range qas {
		statuses[qa["status"].(string)] = true
	}
	if !statuses["pending"] || !statuses["approved"] || !statuses["hidden"] {
		t.Errorf("expected approved, pending and hidden qa rows, got %v", statuses)
	}
	for _, tc := range []struct {
		status string
		wantID int64
	}{
		{"approved", fx.qaOK.ID},
		{"pending", fx.qaPending.ID},
		{"hidden", fx.qaHidden.ID},
	} {
		out = mcpOKTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1", "status": tc.status})
		got := mcpObjects(t, out["qa"])
		if len(got) != 1 || got[0]["id"] != float64(tc.wantID) || mcpInt(out["total"]) != 1 {
			t.Errorf("list_qa status=%s: %+v", tc.status, out)
		}
	}
	if msg := mcpErrTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1", "status": "bogus"}); !strings.Contains(msg, "status must be") {
		t.Errorf("invalid qa status error = %q", msg)
	}
	out = mcpOKTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1", "limit": 1, "offset": 1})
	if mcpInt(out["count"]) != 1 || mcpInt(out["total"]) != 3 || mcpInt(out["limit"]) != 1 || mcpInt(out["offset"]) != 1 {
		t.Errorf("list_qa pagination: %+v", out)
	}
	out = mcpOKTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1", "limit": 99999})
	if mcpInt(out["limit"]) != mcpMaxListLimit {
		t.Errorf("list_qa clamp: limit=%v, want %d", out["limit"], mcpMaxListLimit)
	}

	// list_presentations
	presOut := mcpInvokeTool(t, h, "list_presentations", map[string]any{"code": "demo-night-abc1"})
	mcpAssertNoSecrets(t, fx, presOut.Raw)
	if presOut.IsError {
		t.Fatalf("list_presentations error: %s", presOut.Text)
	}
	out = presOut.Structured
	pres := mcpObjects(t, out["presentations"])
	if mcpInt(out["count"]) != 2 || mcpInt(out["total"]) != 2 || len(pres) != 2 {
		t.Fatalf("unexpected presentation listing: %+v", out)
	}
	p1 := pres[0]
	wantURL := "/api/events/demo-night-abc1/presentations/" + strconv.FormatInt(fx.pres1.ID, 10) + "/download"
	if p1["id"] != float64(fx.pres1.ID) || p1["title"] != "Opening Keynote" || p1["speaker"] != "Alice" ||
		p1["filename"] != "keynote.pdf" || mcpInt(p1["size"]) != 2048 || p1["url"] != wantURL {
		t.Errorf("unexpected presentation payload: %+v", p1)
	}
	if p1["created_at"] == "" {
		t.Error("expected created_at on presentation")
	}
	out = mcpOKTool(t, h, "list_presentations", map[string]any{"code": "demo-night-abc1", "limit": 1, "offset": 1})
	pres = mcpObjects(t, out["presentations"])
	if len(pres) != 1 || pres[0]["id"] != float64(fx.pres2.ID) || mcpInt(out["total"]) != 2 {
		t.Errorf("presentations pagination: %+v", out)
	}
}

// ── Write tool tests ──

func mcpWriteFixture(t *testing.T) (*mcpFixture, http.Handler) {
	t.Helper()
	fx := mcpNewFixture(t)
	oldMedia := MediaDir
	MediaDir = t.TempDir()
	t.Cleanup(func() { MediaDir = oldMedia })
	stub := &stubMailer{}
	oldMailer := DefaultMailer
	DefaultMailer = stub
	t.Cleanup(func() { DefaultMailer = oldMailer })
	h := mcpTestMux(t, mcpTestToken)
	return fx, h
}

func mcpEventFromOut(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	ev, ok := out["event"].(map[string]any)
	if !ok {
		t.Fatalf("missing event in %+v", out)
	}
	return ev
}

func mcpQuestionFromOut(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	q, ok := out["question"].(map[string]any)
	if !ok {
		t.Fatalf("missing question in %+v", out)
	}
	return q
}

func TestMCPWriteRequiresAdminPrincipal(t *testing.T) {
	_, h := mcpWriteFixture(t)

	// The MCP handler without MCPAuth has no principal, so every write tool
	// must refuse even though the JSON-RPC call is well formed.
	raw := http.HandlerFunc(MCP)
	out := mcpInvokeTool(t, raw, "create_event", map[string]any{"name": "Hack"})
	if !out.IsError || !strings.Contains(out.Text, "admin scope required") {
		t.Fatalf("write without principal = isError=%v text=%q", out.IsError, out.Text)
	}
	out = mcpInvokeTool(t, raw, "update_settings", map[string]any{"brand": "X"})
	if !out.IsError || !strings.Contains(out.Text, "admin scope required") {
		t.Fatalf("settings without principal = isError=%v text=%q", out.IsError, out.Text)
	}
	// Existing read tools keep working without the write principal.
	if out := mcpInvokeTool(t, raw, "list_events", map[string]any{}); out.IsError {
		t.Fatalf("read tool regressed: %s", out.Text)
	}

	// Wrong/missing bearer tokens are still rejected by MCPAuth before dispatch.
	writeBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_event","arguments":{"name":"Nope"}}}`
	for _, auth := range []string{"", "Bearer wrong"} {
		rec := mcpReq(h, http.MethodPost, auth, writeBody)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("write with auth %q: expected 401, got %d", auth, rec.Code)
		}
	}
}

func TestMCPEventWriteRoundTrip(t *testing.T) {
	fx, h := mcpWriteFixture(t)

	created := mcpInvokeTool(t, h, "create_event", map[string]any{
		"name": "MCP Summit", "code": "mcp-summit", "description": "Created by MCP", "event_date": "2027-03-04",
	})
	mcpAssertNoSecrets(t, fx, created.Raw)
	if created.IsError {
		t.Fatalf("create_event error: %s", created.Text)
	}
	out := created.Structured
	ev := mcpEventFromOut(t, out)
	id := mcpInt(ev["id"])
	if id <= 0 || ev["name"] != "MCP Summit" || ev["code"] != "mcp-summit" ||
		ev["description"] != "Created by MCP" || ev["event_date"] != "2027-03-04" {
		t.Fatalf("unexpected created event: %+v", ev)
	}

	// Visible via read tool.
	got := mcpOKTool(t, h, "get_event", map[string]any{"id": id})
	if gotEv := mcpEventFromOut(t, got); gotEv["code"] != "mcp-summit" {
		t.Fatalf("get_event after create: %+v", gotEv)
	}

	// Duplicate desired code falls back to a generated unique code (REST parity).
	out = mcpOKTool(t, h, "create_event", map[string]any{"name": "Duplicate Code", "code": "mcp-summit"})
	dup := mcpEventFromOut(t, out)
	if dup["code"] == "mcp-summit" || dup["code"] == "" {
		t.Fatalf("expected generated code for duplicate, got %+v", dup)
	}

	// Update by code, including new_code.
	out = mcpOKTool(t, h, "update_event", map[string]any{
		"code": "mcp-summit", "name": "MCP Summit v2", "status": "live",
		"feedback_open": true, "new_code": "mcp-summit-v2",
	})
	upd := mcpEventFromOut(t, out)
	if mcpInt(upd["id"]) != id || upd["name"] != "MCP Summit v2" || upd["status"] != "live" ||
		upd["feedback_open"] != true || upd["code"] != "mcp-summit-v2" {
		t.Fatalf("unexpected updated event: %+v", upd)
	}
	// Old code no longer resolves; new code does.
	if msg := mcpErrTool(t, h, "get_event", map[string]any{"code": "mcp-summit"}); !strings.Contains(msg, "not found") {
		t.Fatalf("old code should be gone, got %q", msg)
	}
	got = mcpOKTool(t, h, "get_event", map[string]any{"code": "mcp-summit-v2"})
	if mcpEventFromOut(t, got)["status"] != "live" {
		t.Fatalf("get_event after update: %+v", got)
	}

	// Validation and conflicts.
	if msg := mcpErrTool(t, h, "create_event", map[string]any{"name": "   "}); !strings.Contains(msg, "name is required") {
		t.Errorf("empty name error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_event", map[string]any{"id": id, "status": "bogus"}); !strings.Contains(msg, "status must be") {
		t.Errorf("invalid event status error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_event", map[string]any{"id": id, "name": " "}); !strings.Contains(msg, "name is required") {
		t.Errorf("empty event name error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_event", map[string]any{"id": id, "new_code": "demo-night-abc1"}); !strings.Contains(msg, "code already exists") {
		t.Errorf("duplicate new_code error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_event", map[string]any{"id": 999999, "name": "X"}); !strings.Contains(msg, "not found") {
		t.Errorf("missing event update error = %q", msg)
	}

	// Delete is visible through the read tool.
	out = mcpOKTool(t, h, "delete_event", map[string]any{"id": id})
	if out["deleted"] != true || mcpInt(out["id"]) != id {
		t.Fatalf("unexpected delete result: %+v", out)
	}
	if msg := mcpErrTool(t, h, "get_event", map[string]any{"id": id}); !strings.Contains(msg, "not found") {
		t.Errorf("deleted event still readable: %q", msg)
	}
	// Deleting an event must not remove the other seeded events.
	events := mcpObjects(t, mcpOKTool(t, h, "list_events", map[string]any{})["events"])
	if len(events) != 3 { // event1, event2 and the duplicate-code event
		t.Errorf("expected 3 remaining events, got %d: %+v", len(events), events)
	}
}

func TestMCPQuestionWriteRoundTrip(t *testing.T) {
	_, h := mcpWriteFixture(t)

	out := mcpOKTool(t, h, "create_question", map[string]any{
		"code": "demo-night-abc1", "kind": "poll", "mode": "live", "prompt": "Favorite editor?",
		"options": []string{"vim", "emacs"}, "show_results": false,
	})
	q := mcpQuestionFromOut(t, out)
	qid := mcpInt(q["id"])
	if qid <= 0 || q["prompt"] != "Favorite editor?" || q["kind"] != "poll" || q["status"] != "draft" || q["show_results"] != false {
		t.Fatalf("unexpected created question: %+v", q)
	}
	if opts := q["options"].([]any); len(opts) != 2 || opts[0] != "vim" || opts[1] != "emacs" {
		t.Fatalf("unexpected options: %+v", q["options"])
	}
	qs := mcpObjects(t, mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1"})["questions"])
	if len(qs) != 3 {
		t.Fatalf("expected 3 questions after create, got %d", len(qs))
	}

	// Update prompt/options/status and media validation.
	out = mcpOKTool(t, h, "update_question", map[string]any{
		"code": "demo-night-abc1", "question_id": qid, "prompt": "Preferred editor?",
		"options": []string{"GoLand", "VS Code", "Neovim"}, "status": "draft", "position": 4, "show_results": true,
	})
	upd := mcpQuestionFromOut(t, out)
	if upd["prompt"] != "Preferred editor?" || upd["position"] != float64(4) || upd["show_results"] != true {
		t.Fatalf("unexpected updated question: %+v", upd)
	}
	if msg := mcpErrTool(t, h, "update_question", map[string]any{"code": "demo-night-abc1", "question_id": qid, "options": []string{"only-one"}}); !strings.Contains(msg, "at least 2 options") {
		t.Errorf("poll with one option error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_question", map[string]any{"code": "demo-night-abc1", "question_id": qid, "media_url": "javascript:alert(1)", "media_type": "image"}); !strings.Contains(msg, "media_url") {
		t.Errorf("invalid media url error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "create_question", map[string]any{"code": "demo-night-abc1", "kind": "nope", "prompt": "x"}); !strings.Contains(msg, "unknown question kind") {
		t.Errorf("invalid kind error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "create_question", map[string]any{"code": "demo-night-abc1", "prompt": ""}); !strings.Contains(msg, "prompt is required") {
		t.Errorf("empty prompt error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "create_question", map[string]any{"code": "demo-night-abc1", "mode": "weird", "prompt": "x"}); !strings.Contains(msg, "mode must be") {
		t.Errorf("invalid mode error = %q", msg)
	}

	// Cross-event isolation: event2 has no question with qid.
	if msg := mcpErrTool(t, h, "update_question", map[string]any{"code": "second-meetup-xyz2", "question_id": qid, "prompt": "Hijack"}); !strings.Contains(msg, "does not belong") {
		t.Errorf("cross-event update error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "delete_question", map[string]any{"code": "second-meetup-xyz2", "question_id": qid}); !strings.Contains(msg, "does not belong") {
		t.Errorf("cross-event delete error = %q", msg)
	}

	// Media upload (PNG signature) then attach to the question.
	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, bytes.Repeat([]byte{0}, 32)...)
	mout := mcpOKTool(t, h, "upload_question_media", map[string]any{
		"code": "demo-night-abc1", "filename": "diagram.png", "content_base64": base64.StdEncoding.EncodeToString(png),
	})
	media := mout["media"].(map[string]any)
	mediaURL, _ := media["url"].(string)
	if media["media_type"] != "image" || media["filename"] != "diagram.png" || mcpInt(media["size"]) != len(png) ||
		!strings.HasPrefix(mediaURL, "/media/") || !strings.HasSuffix(mediaURL, ".png") {
		t.Fatalf("unexpected media upload: %+v", media)
	}
	if _, err := os.Stat(filepath.Join(MediaDir, strings.TrimPrefix(mediaURL, "/media/"))); err != nil {
		t.Fatalf("uploaded media file missing: %v", err)
	}
	out = mcpOKTool(t, h, "update_question", map[string]any{
		"code": "demo-night-abc1", "question_id": qid, "media_url": mediaURL, "media_type": "image",
	})
	if upd := mcpQuestionFromOut(t, out); upd["media_url"] != mediaURL || upd["media_type"] != "image" {
		t.Fatalf("media not attached: %+v", upd)
	}
	if msg := mcpErrTool(t, h, "upload_question_media", map[string]any{
		"code": "demo-night-abc1", "filename": "bad.bin", "content_base64": base64.StdEncoding.EncodeToString([]byte("not media")),
	}); !strings.Contains(msg, "unsupported media type") {
		t.Errorf("unsupported media error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "upload_question_media", map[string]any{
		"code": "demo-night-abc1", "filename": "x.png", "content_base64": "!!!not-base64!!!",
	}); !strings.Contains(msg, "valid base64") {
		t.Errorf("bad base64 error = %q", msg)
	}

	// Activate makes it live and closes other live questions; close then closes it.
	out = mcpOKTool(t, h, "activate_question", map[string]any{"code": "demo-night-abc1", "question_id": qid})
	if act := mcpQuestionFromOut(t, out); act["status"] != "live" {
		t.Fatalf("activated question: %+v", act)
	}
	qs = mcpObjects(t, mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1", "status": "live"})["questions"])
	if len(qs) != 1 || mcpInt(qs[0]["id"]) != qid {
		t.Fatalf("expected exactly new question live, got %+v", qs)
	}
	out = mcpOKTool(t, h, "close_question", map[string]any{"code": "demo-night-abc1", "question_id": qid})
	if cl := mcpQuestionFromOut(t, out); cl["status"] != "closed" {
		t.Fatalf("closed question: %+v", cl)
	}

	// Delete removes it from the read tool.
	out = mcpOKTool(t, h, "delete_question", map[string]any{"code": "demo-night-abc1", "question_id": qid})
	if out["deleted"] != true || mcpInt(out["id"]) != qid {
		t.Fatalf("unexpected question delete: %+v", out)
	}
	qs = mcpObjects(t, mcpOKTool(t, h, "list_questions", map[string]any{"code": "demo-night-abc1"})["questions"])
	if len(qs) != 2 {
		t.Fatalf("expected 2 questions after delete, got %d", len(qs))
	}
}

func TestMCPQAWriteRoundTrip(t *testing.T) {
	fx, h := mcpWriteFixture(t)

	// Pending fixture entry can be approved.
	out := mcpOKTool(t, h, "update_qa", map[string]any{"code": "demo-night-abc1", "qa_id": fx.qaPending.ID, "status": "approved"})
	qa, ok := out["qa"].(map[string]any)
	if !ok || mcpInt(qa["id"]) != mcpInt(float64(fx.qaPending.ID)) || qa["status"] != "approved" {
		t.Fatalf("unexpected updated qa: %+v", out)
	}
	rows := mcpObjects(t, mcpOKTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1", "status": "approved"})["qa"])
	found := false
	for _, row := range rows {
		if mcpInt(row["id"]) == mcpInt(float64(fx.qaPending.ID)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("approved QA not visible via list_qa: %+v", rows)
	}

	if msg := mcpErrTool(t, h, "update_qa", map[string]any{"code": "demo-night-abc1", "qa_id": fx.qaPending.ID, "status": "pending"}); !strings.Contains(msg, "status must be") {
		t.Errorf("invalid qa status error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_qa", map[string]any{"code": "demo-night-abc1", "qa_id": 999999, "status": "hidden"}); !strings.Contains(msg, "not found") {
		t.Errorf("missing qa error = %q", msg)
	}
	foreign, err := db.CreateQA(fx.event2.ID, "Foreign question", "Eve")
	if err != nil {
		t.Fatalf("create foreign qa: %v", err)
	}
	if msg := mcpErrTool(t, h, "update_qa", map[string]any{"code": "demo-night-abc1", "qa_id": foreign.ID, "status": "hidden"}); !strings.Contains(msg, "does not belong") {
		t.Errorf("cross-event qa update error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "delete_qa", map[string]any{"code": "demo-night-abc1", "qa_id": foreign.ID}); !strings.Contains(msg, "does not belong") {
		t.Errorf("cross-event qa delete error = %q", msg)
	}

	out = mcpOKTool(t, h, "delete_qa", map[string]any{"code": "demo-night-abc1", "qa_id": fx.qaHidden.ID})
	if out["deleted"] != true || mcpInt(out["id"]) != mcpInt(float64(fx.qaHidden.ID)) {
		t.Fatalf("unexpected delete qa result: %+v", out)
	}
	all := mcpObjects(t, mcpOKTool(t, h, "list_qa", map[string]any{"code": "demo-night-abc1"})["qa"])
	for _, row := range all {
		if mcpInt(row["id"]) == mcpInt(float64(fx.qaHidden.ID)) {
			t.Fatalf("deleted QA still listed: %+v", row)
		}
	}
	if len(all) != 2 { // qaOK and qaPending remain on event1
		t.Fatalf("expected 2 QA rows left on event1, got %d", len(all))
	}
}

func TestMCPPresentationWriteRoundTrip(t *testing.T) {
	fx, h := mcpWriteFixture(t)

	payload := []byte("%PDF-1.4 fake presentation")
	out := mcpOKTool(t, h, "upload_presentation", map[string]any{
		"code": "demo-night-abc1", "title": "MCP Deck", "speaker": "Ada",
		"filename": "../../slides.pdf", "content_base64": base64.StdEncoding.EncodeToString(payload),
	})
	pres := out["presentation"].(map[string]any)
	pid := mcpInt(pres["id"])
	if pid <= 0 || pres["title"] != "MCP Deck" || pres["speaker"] != "Ada" || pres["filename"] != "slides.pdf" ||
		mcpInt(pres["size"]) != len(payload) {
		t.Fatalf("unexpected uploaded presentation: %+v", pres)
	}
	wantURL := "/api/events/demo-night-abc1/presentations/" + strconv.Itoa(pid) + "/download"
	if pres["url"] != wantURL {
		t.Fatalf("presentation url = %v, want %s", pres["url"], wantURL)
	}
	// File stored under a generated name inside MediaDir (not traversal).
	rows, err := db.ListPresentations(fx.event1.ID)
	if err != nil {
		t.Fatalf("list presentations: %v", err)
	}
	var stored string
	for _, row := range rows {
		if row.ID == int64(pid) {
			stored = row.Filename
		}
	}
	if stored == "" || filepath.Base(stored) != stored {
		t.Fatalf("stored filename not sanitized: %q", stored)
	}
	if _, err := os.Stat(filepath.Join(MediaDir, stored)); err != nil {
		t.Fatalf("stored presentation file missing: %v", err)
	}

	// Visible via read tool.
	listed := mcpObjects(t, mcpOKTool(t, h, "list_presentations", map[string]any{"code": "demo-night-abc1"})["presentations"])
	if len(listed) != 3 {
		t.Fatalf("expected 3 presentations, got %d", len(listed))
	}

	// Cross-event delete rejected.
	if msg := mcpErrTool(t, h, "delete_presentation", map[string]any{"code": "second-meetup-xyz2", "presentation_id": pid}); !strings.Contains(msg, "does not belong") {
		t.Errorf("cross-event presentation delete error = %q", msg)
	}
	// Delete removes DB row and stored file.
	out = mcpOKTool(t, h, "delete_presentation", map[string]any{"code": "demo-night-abc1", "presentation_id": pid})
	if out["deleted"] != true || mcpInt(out["id"]) != pid {
		t.Fatalf("unexpected delete presentation: %+v", out)
	}
	if _, err := os.Stat(filepath.Join(MediaDir, stored)); !os.IsNotExist(err) {
		t.Errorf("stored file should be removed, stat err = %v", err)
	}
	if _, err := db.GetPresentation(int64(pid)); err == nil {
		t.Error("deleted presentation still in DB")
	}
	if msg := mcpErrTool(t, h, "delete_presentation", map[string]any{"code": "demo-night-abc1", "presentation_id": pid}); !strings.Contains(msg, "not found") {
		t.Errorf("second delete error = %q", msg)
	}

	// Validation for uploads/uploads deletion.
	if msg := mcpErrTool(t, h, "upload_presentation", map[string]any{"code": "demo-night-abc1", "filename": "", "content_base64": "aGk="}); !strings.Contains(msg, "filename is required") {
		t.Errorf("empty filename error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "upload_presentation", map[string]any{"code": "demo-night-abc1", "filename": "a.pdf", "content_base64": ""}); !strings.Contains(msg, "content_base64 is required") {
		t.Errorf("empty content error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "delete_presentation", map[string]any{"code": "demo-night-abc1", "presentation_id": 0}); !strings.Contains(msg, "presentation_id") {
		t.Errorf("invalid presentation id error = %q", msg)
	}
}

func TestMCPSettingsWriteRoundTrip(t *testing.T) {
	fx, h := mcpWriteFixture(t)

	updated := mcpInvokeTool(t, h, "update_settings", map[string]any{
		"brand": "MCP Conf", "umami_script_url": "https://analytics.example/script.js",
		"umami_website_id": "site-42", "tracking_enabled": true,
	})
	mcpAssertNoSecrets(t, fx, updated.Raw)
	if updated.IsError {
		t.Fatalf("update_settings error: %s", updated.Text)
	}
	out := updated.Structured
	if out["brand"] != "MCP Conf" {
		t.Fatalf("brand = %v", out["brand"])
	}
	analytics, _ := out["analytics"].(map[string]any)
	if analytics["umami_script_url"] != "https://analytics.example/script.js" ||
		analytics["umami_website_id"] != "site-42" || analytics["tracking_enabled"] != true {
		t.Fatalf("unexpected analytics settings: %+v", analytics)
	}
	if brand, _ := db.GetBranding(); brand != "MCP Conf" {
		t.Fatalf("stored brand = %q", brand)
	}
	if a, _ := db.GetAnalyticsSettings(); a.UmamiWebsiteID != "site-42" || !a.TrackingEnabled {
		t.Fatalf("stored analytics = %+v", a)
	}

	// Partial update preserves the other analytics fields.
	out = mcpOKTool(t, h, "update_settings", map[string]any{"tracking_enabled": false})
	analytics, _ = out["analytics"].(map[string]any)
	if analytics["tracking_enabled"] != false || analytics["umami_website_id"] != "site-42" ||
		analytics["umami_script_url"] != "https://analytics.example/script.js" || out["brand"] != "MCP Conf" {
		t.Fatalf("partial update changed unrelated fields: %+v", out)
	}

	// Validation: empty call, bad URL, and non-safe/credential fields.
	if msg := mcpErrTool(t, h, "update_settings", map[string]any{}); !strings.Contains(msg, "no settings provided") {
		t.Errorf("empty settings error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_settings", map[string]any{"umami_script_url": "javascript:alert(1)"}); !strings.Contains(msg, "http(s)") {
		t.Errorf("bad script url error = %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_settings", map[string]any{"smtp_pass": "hunter2"}); !strings.Contains(msg, "unknown field") {
		t.Errorf("smtp_pass should be rejected as unknown field, got %q", msg)
	}
	if msg := mcpErrTool(t, h, "update_settings", map[string]any{"otel_headers": "Authorization=secret"}); !strings.Contains(msg, "unknown field") {
		t.Errorf("otel_headers should be rejected as unknown field, got %q", msg)
	}
	// Rejected writes leave stored settings intact.
	if brand, _ := db.GetBranding(); brand != "MCP Conf" {
		t.Fatalf("brand changed after rejected writes: %q", brand)
	}
	if a, _ := db.GetAnalyticsSettings(); a.UmamiWebsiteID != "site-42" {
		t.Fatalf("analytics changed after rejected writes: %+v", a)
	}

	// Clearing public analytics URL/ID works explicitly.
	out = mcpOKTool(t, h, "update_settings", map[string]any{"umami_script_url": "", "umami_website_id": ""})
	analytics, _ = out["analytics"].(map[string]any)
	if analytics["umami_script_url"] != "" || analytics["umami_website_id"] != "" {
		t.Fatalf("analytics not cleared: %+v", analytics)
	}
}

func TestMCPWriteRejectsMalformedUnknownAndCookieOnly(t *testing.T) {
	_, h := mcpWriteFixture(t)

	// Malformed types become tool errors, not RPC errors.
	cases := []struct {
		tool string
		args any
		want string
	}{
		{"create_event", map[string]any{"name": 5}, "invalid tool arguments"},
		{"update_question", map[string]any{"code": "demo-night-abc1", "question_id": "x"}, "invalid tool arguments"},
		{"update_qa", map[string]any{"code": "demo-night-abc1", "qa_id": 1, "status": "approved", "extra": true}, "unknown field"},
		{"update_settings", map[string]any{"tracking_enabled": "yes"}, "invalid tool arguments"},
	}
	for _, tc := range cases {
		out := mcpInvokeTool(t, h, tc.tool, tc.args)
		if !out.IsError || !strings.Contains(out.Text, tc.want) {
			t.Errorf("%s args %v: isError=%v text=%q, want %q", tc.tool, tc.args, out.IsError, out.Text, tc.want)
		}
	}

	// A real admin session cookie cannot authorize a write tool call: the MCP
	// route is bearer-only.
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_event","arguments":{"name":"Cookie Event"}}}`
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "session-token-secret"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only write: expected 401, got %d: %s", rec.Code, rec.Body.String())
	}
}
