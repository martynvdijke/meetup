package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	wantNames := []string{"list_events", "get_event", "get_event_stats", "list_questions", "list_qa", "list_presentations"}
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
		for _, forbidden := range []string{"create", "update", "delete", "set_", "add_", "remove", "vote", "submit", "upload"} {
			if strings.Contains(tool.Name, forbidden) {
				t.Errorf("tool %s looks like a write tool", tool.Name)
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
