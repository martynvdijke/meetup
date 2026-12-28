package handlers

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"meetup/db"
)

// MCP server over Streamable HTTP (JSON-RPC 2.0) for meetup.
//
// It is machine-to-machine only: every request must carry
// "Authorization: Bearer <MEETUP_MCP_TOKEN>". The token is a single operator
// secret configured through the environment; when it is empty the endpoint is
// disabled and answers 401 to everything. Browser sessions (cookies) are never
// accepted and no CSRF token is required, because the bearer token is not an
// ambient credential. The token maps to an admin principal: read tools return
// aggregated event data, and admin-scoped write tools manage events, questions,
// Q&A, presentations and safe non-secret settings. Users, sessions, participant
// tokens, mail/SMTP credentials and other secrets are never returned.

const (
	mcpServerName       = "meetup"
	mcpServerVersion    = "1.0.0"
	mcpDefaultProtocol  = "2025-11-25"
	mcpMaxRequestBody   = 4 << 20
	mcpDefaultListLimit = 50
	mcpMaxListLimit     = 200
	// mcpTokenEnv names the environment variable holding the bearer token.
	mcpTokenEnv = "MEETUP_MCP_TOKEN"
)

// mcpSupportedProtocols lists the MCP revisions the initialize handshake
// accepts, newest last. An unknown requested revision falls back to
// mcpDefaultProtocol.
var mcpSupportedProtocols = []string{
	"2024-11-05",
	"2025-03-26",
	"2025-06-18",
	"2025-11-25",
}

func mcpSupportedProtocol(version string) bool {
	for _, v := range mcpSupportedProtocols {
		if version == v {
			return true
		}
	}
	return false
}

// MCPAuth guards the MCP endpoint with a constant-time comparison against the
// MEETUP_MCP_TOKEN environment variable. Missing, malformed or wrong bearer
// credentials receive a JSON 401 with a WWW-Authenticate challenge. An unset
// or empty MEETUP_MCP_TOKEN disables the endpoint entirely.
func MCPAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(os.Getenv(mcpTokenEnv))
		provided := mcpBearerToken(r)
		if expected == "" || provided == "" ||
			subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			reason := "invalid_token"
			if expected == "" {
				reason = "mcp_disabled"
			} else if provided == "" {
				reason = "missing_token"
			}
			recordAuditEntry(r, db.AuditEntry{
				ActorType:     "api_token",
				ActorID:       "mcp",
				ActorUsername: "mcp",
				AuthMethod:    "bearer",
				Action:        "auth.mcp.unauthorized",
				EntityType:    "route",
				EntityID:      "/api/mcp",
				Summary:       "MCP request rejected: " + reason,
				Metadata:      auditMeta(map[string]any{"reason": reason}),
				Outcome:       "denied",
				HTTPStatus:    http.StatusUnauthorized,
			})
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeMCPJSON(w, http.StatusUnauthorized, rpcResponse{
				JSONRPC: "2.0",
				ID:      rpcNullID,
				Error:   &rpcError{Code: -32001, Message: "unauthorized"},
			})
			return
		}
		// The operator bearer token maps to an admin principal. Inject both the
		// MCP principal used by write-tool authorization and a synthetic admin
		// user so handlers behave exactly like an authenticated admin session.
		ctx := withMCPPrincipal(r.Context(), mcpPrincipal{Username: "mcp", Role: "admin"})
		ctx = withUser(ctx, &db.User{Username: "mcp", Role: "admin"})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// mcpBearerToken extracts the credential from an "Authorization: Bearer ..."
// header. The scheme is matched case-insensitively per RFC 7235; other schemes
// and empty credentials return "".
func mcpBearerToken(r *http.Request) string {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

// ── JSON-RPC 2.0 wire types ──

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var rpcNullID = json.RawMessage("null")

func writeMCPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			log.Printf("mcp: write response: %v", err)
		}
	}
}

// MCP is the /api/mcp endpoint. It serves JSON-RPC 2.0 requests used by MCP
// Streamable HTTP: POST carries requests and notifications; other methods get
// 405 with "Allow: POST" (as permitted by the MCP spec).
func MCP(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(withAuditRequest(r.Context(), r))
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeMCPJSON(w, http.StatusMethodNotAllowed, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "method not allowed; use POST"},
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, mcpMaxRequestBody+1))
	if err != nil {
		writeMCPJSON(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "failed to read request body"},
		})
		return
	}
	if len(body) > mcpMaxRequestBody {
		writeMCPJSON(w, http.StatusRequestEntityTooLarge, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "request body too large"},
		})
		return
	}

	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		writeMCPJSON(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32600, Message: "JSON-RPC batch requests are not supported"},
		})
		return
	}

	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeMCPJSON(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      rpcNullID,
			Error:   &rpcError{Code: -32700, Message: "parse error"},
		})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if len(id) == 0 {
			id = rpcNullID
		}
		writeMCPJSON(w, http.StatusBadRequest, rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32600, Message: "invalid JSON-RPC request"},
		})
		return
	}

	protocol := mcpNegotiateProtocol(r, req)
	w.Header().Set("MCP-Protocol-Version", protocol)

	// JSON-RPC notifications have no id and expect no response body.
	if len(req.ID) == 0 {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, rpcErr := mcpDispatch(r.Context(), req)
	if rpcErr != nil {
		writeMCPJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr})
		return
	}
	writeMCPJSON(w, http.StatusOK, rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
}

// mcpNegotiateProtocol picks the protocol revision for the response header and
// initialize result. initialize negotiates from params.protocolVersion; later
// requests echo a supported MCP-Protocol-Version request header, otherwise the
// default revision is reported.
func mcpNegotiateProtocol(r *http.Request, req rpcRequest) string {
	if req.Method == "initialize" {
		if len(req.Params) > 0 {
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if json.Unmarshal(req.Params, &params) == nil && mcpSupportedProtocol(params.ProtocolVersion) {
				return params.ProtocolVersion
			}
		}
		return mcpDefaultProtocol
	}
	if h := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version")); mcpSupportedProtocol(h) {
		return h
	}
	return mcpDefaultProtocol
}

func mcpDispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		version := mcpDefaultProtocol
		if len(req.Params) > 0 {
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if json.Unmarshal(req.Params, &params) == nil && mcpSupportedProtocol(params.ProtocolVersion) {
				version = params.ProtocolVersion
			}
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    mcpServerName,
				"version": mcpServerVersion,
			},
			"instructions": "Admin-scoped access to meetup events: live polls, Q&A boards, feedback, participation statistics, presentation uploads and event management. Read with list_events, get_event, get_event_stats, list_questions, list_qa and list_presentations. Write with create_event/update_event/delete_event, create_question/update_question/delete_question/upload_question_media/activate_question/close_question, update_qa/delete_qa, upload_presentation/delete_presentation, and update_settings for safe non-secret settings. Participant identities, admin users, mail credentials and secrets are never exposed.",
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{"tools": mcpToolDefinitions()}, nil

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
			return nil, &rpcError{Code: -32602, Message: "tools/call requires a tool name"}
		}
		if !mcpToolExists(params.Name) {
			return nil, &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)}
		}
		result, err := mcpCallTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return mcpToolErrorResult(err.Error()), nil
		}
		return mcpToolResult(result), nil

	case "notifications/initialized", "notifications/cancelled":
		return map[string]any{}, nil

	default:
		if strings.HasPrefix(req.Method, "notifications/") {
			return map[string]any{}, nil
		}
		return nil, &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
}

func mcpToolErrorResult(message string) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": message}},
		"isError": true,
	}
}

func mcpToolResult(v any) map[string]any {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return mcpToolErrorResult("failed to encode tool result")
	}
	return map[string]any{
		"content":           []map[string]any{{"type": "text", "text": string(b)}},
		"structuredContent": v,
	}
}

// ── Tool schemas ──

func mcpInputSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func mcpLimitSchema() map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     1,
		"maximum":     mcpMaxListLimit,
		"default":     mcpDefaultListLimit,
		"description": fmt.Sprintf("Maximum number of items to return (default %d, max %d).", mcpDefaultListLimit, mcpMaxListLimit),
	}
}

func mcpOffsetSchema() map[string]any {
	return map[string]any{
		"type":        "integer",
		"minimum":     0,
		"default":     0,
		"description": "Number of items to skip before returning results (default 0).",
	}
}

func mcpEventRefProps() map[string]any {
	return map[string]any{
		"id":   map[string]any{"type": "integer", "minimum": 1, "description": "Event ID (alternative to code)."},
		"code": map[string]any{"type": "string", "description": "Event code, e.g. from /e/{code} (alternative to id)."},
	}
}

func mcpToolDefinitions() []map[string]any {
	return append(mcpReadToolDefinitions(), mcpWriteToolDefinitions()...)
}

func mcpReadToolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "list_events",
			"description": "List meetup events, newest first, with status, date and question/QA counters. Supports an optional status filter and limit/offset pagination.",
			"inputSchema": mcpInputSchema(map[string]any{
				"status": map[string]any{
					"type":        "string",
					"enum":        []string{"draft", "live", "closed", "open", "all"},
					"description": "Filter by event status (default all).",
				},
				"limit":  mcpLimitSchema(),
				"offset": mcpOffsetSchema(),
			}),
		},
		{
			"name":        "get_event",
			"description": "Get one event by id or code: name, description, date, status, feedback_open and counters.",
			"inputSchema": mcpInputSchema(mcpEventRefProps()),
		},
		{
			"name":        "get_event_stats",
			"description": "Get participation and response statistics for one event: participants, answered participants, response and feedback rates, per-question aggregate results and feedback results.",
			"inputSchema": mcpInputSchema(mcpEventRefProps()),
		},
		{
			"name":        "list_questions",
			"description": "List an event's questions with aggregate results (option counts, ranking scores, NPS, respondents). Feedback questions are excluded unless include_feedback is true.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id":               map[string]any{"type": "integer", "minimum": 1, "description": "Event ID (alternative to code)."},
				"code":             map[string]any{"type": "string", "description": "Event code (alternative to id)."},
				"status":           map[string]any{"type": "string", "enum": []string{"draft", "live", "closed", "all"}, "description": "Filter by question status (default all)."},
				"include_feedback": map[string]any{"type": "boolean", "description": "Include feedback-form questions (default false)."},
				"limit":            mcpLimitSchema(),
				"offset":           mcpOffsetSchema(),
			}),
		},
		{
			"name":        "list_qa",
			"description": "List an event's audience Q&A submissions, ordered by votes (highest first), with moderation status. Supports status filters and limit/offset pagination.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id":     map[string]any{"type": "integer", "minimum": 1, "description": "Event ID (alternative to code)."},
				"code":   map[string]any{"type": "string", "description": "Event code (alternative to id)."},
				"status": map[string]any{"type": "string", "enum": []string{"all", "pending", "approved", "answered", "hidden"}, "description": "Filter by moderation status (default all)."},
				"limit":  mcpLimitSchema(),
				"offset": mcpOffsetSchema(),
			}),
		},
		{
			"name":        "list_presentations",
			"description": "List an event's uploaded presentations with title, speaker, filename, size and download URL.",
			"inputSchema": mcpInputSchema(map[string]any{
				"id":     map[string]any{"type": "integer", "minimum": 1, "description": "Event ID (alternative to code)."},
				"code":   map[string]any{"type": "string", "description": "Event code (alternative to id)."},
				"limit":  mcpLimitSchema(),
				"offset": mcpOffsetSchema(),
			}),
		},
	}
}

func mcpToolExists(name string) bool {
	for _, t := range mcpToolDefinitions() {
		if t["name"] == name {
			return true
		}
	}
	return false
}

// ── Argument helpers ──

func decodeMCPArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	return nil
}

func clampMCPLimit(limit int) int {
	if limit <= 0 {
		return mcpDefaultListLimit
	}
	if limit > mcpMaxListLimit {
		return mcpMaxListLimit
	}
	return limit
}

func clampMCPOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

// mcpPaginate clamps limit/offset and returns the requested page together with
// the total number of matched items and the effective limit/offset.
func mcpPaginate[T any](items []T, limit, offset int) (page []T, total, usedLimit, usedOffset int) {
	total = len(items)
	usedLimit = clampMCPLimit(limit)
	usedOffset = clampMCPOffset(offset)
	if usedOffset >= total {
		return []T{}, total, usedLimit, usedOffset
	}
	end := usedOffset + usedLimit
	if end > total {
		end = total
	}
	return items[usedOffset:end], total, usedLimit, usedOffset
}

// mcpEventRef resolves an event by id or code.
type mcpEventRef struct {
	ID   int64
	Code string
}

func (ref mcpEventRef) resolve() (*db.Event, error) {
	if ref.ID < 0 {
		return nil, fmt.Errorf("id must be a positive integer")
	}
	if ref.ID > 0 {
		ev, err := db.GetEventByID(ref.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("event with id %d not found", ref.ID)
		}
		if err != nil {
			log.Printf("mcp: get event %d: %v", ref.ID, err)
			return nil, fmt.Errorf("failed to query event")
		}
		return ev, nil
	}
	code := strings.TrimSpace(ref.Code)
	if code == "" {
		return nil, fmt.Errorf("provide either id or code")
	}
	ev, err := db.GetEventByCode(code)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("event with code %q not found", code)
	}
	if err != nil {
		log.Printf("mcp: get event %q: %v", code, err)
		return nil, fmt.Errorf("failed to query event")
	}
	return ev, nil
}

// ── DTOs (aggregate data only; never users, sessions, participant tokens or settings) ──

type mcpEvent struct {
	ID             int64  `json:"id"`
	Code           string `json:"code"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	EventDate      string `json:"event_date"`
	Status         string `json:"status"`
	FeedbackOpen   bool   `json:"feedback_open"`
	CreatedAt      string `json:"created_at,omitempty"`
	QuestionCount  int    `json:"question_count"`
	PendingQACount int    `json:"pending_qa_count"`
}

func mcpTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func mcpEventDTO(ev *db.Event) mcpEvent {
	return mcpEvent{
		ID:             ev.ID,
		Code:           ev.Code,
		Name:           ev.Name,
		Description:    ev.Description,
		EventDate:      ev.EventDate,
		Status:         ev.Status,
		FeedbackOpen:   ev.FeedbackOpen,
		CreatedAt:      mcpTime(ev.CreatedAt),
		QuestionCount:  ev.QuestionCount,
		PendingQACount: ev.PendingQACount,
	}
}

type mcpQuestion struct {
	ID          int64       `json:"id"`
	EventID     int64       `json:"event_id"`
	Kind        string      `json:"kind"`
	Mode        string      `json:"mode"`
	Prompt      string      `json:"prompt"`
	Options     []string    `json:"options"`
	Position    int         `json:"position"`
	Status      string      `json:"status"`
	ShowResults bool        `json:"show_results"`
	IsFeedback  bool        `json:"is_feedback"`
	MediaURL    string      `json:"media_url,omitempty"`
	MediaType   string      `json:"media_type,omitempty"`
	Results     []db.Result `json:"results"`
	Total       int         `json:"total"`
	Respondents int         `json:"respondents"`
	NPS         *int        `json:"nps,omitempty"`
	CreatedAt   string      `json:"created_at,omitempty"`
}

func mcpQuestionDTO(q db.Question) mcpQuestion {
	opts := q.Options
	if opts == nil {
		opts = []string{}
	}
	results := q.Results
	if results == nil {
		results = []db.Result{}
	}
	return mcpQuestion{
		ID:          q.ID,
		EventID:     q.EventID,
		Kind:        q.Kind,
		Mode:        q.Mode,
		Prompt:      q.Prompt,
		Options:     opts,
		Position:    q.Position,
		Status:      q.Status,
		ShowResults: q.ShowResults,
		IsFeedback:  q.IsFeedback,
		MediaURL:    q.MediaURL,
		MediaType:   q.MediaType,
		Results:     results,
		Total:       q.Total,
		Respondents: q.Respondents,
		NPS:         q.NPS,
		CreatedAt:   mcpTime(q.CreatedAt),
	}
}

type mcpQA struct {
	ID        int64  `json:"id"`
	EventID   int64  `json:"event_id"`
	Body      string `json:"body"`
	Author    string `json:"author"`
	Status    string `json:"status"`
	Votes     int    `json:"votes"`
	CreatedAt string `json:"created_at,omitempty"`
}

func mcpQADTO(q db.QAQuestion) mcpQA {
	return mcpQA{
		ID:        q.ID,
		EventID:   q.EventID,
		Body:      q.Body,
		Author:    q.Author,
		Status:    q.Status,
		Votes:     q.Votes,
		CreatedAt: mcpTime(q.CreatedAt),
	}
}

type mcpPresentation struct {
	ID        int64  `json:"id"`
	EventID   int64  `json:"event_id"`
	Title     string `json:"title"`
	Speaker   string `json:"speaker"`
	Filename  string `json:"filename"`
	Size      int64  `json:"size"`
	URL       string `json:"url"`
	CreatedAt string `json:"created_at,omitempty"`
}

func mcpPresentationDTO(p db.Presentation, eventCode string) mcpPresentation {
	return mcpPresentation{
		ID:        p.ID,
		EventID:   p.EventID,
		Title:     p.Title,
		Speaker:   p.Speaker,
		Filename:  p.Filename,
		Size:      p.Size,
		URL:       "/api/events/" + eventCode + "/presentations/" + strconv.FormatInt(p.ID, 10) + "/download",
		CreatedAt: mcpTime(p.CreatedAt),
	}
}

type mcpStats struct {
	Participants     int     `json:"participants"`
	Answered         int     `json:"answered"`
	ResponseRate     float64 `json:"response_rate"`
	Answers          int     `json:"answers"`
	Questions        int     `json:"questions"`
	QA               int     `json:"qa"`
	Votes            int     `json:"votes"`
	FeedbackAnswered int     `json:"feedback_answered"`
	FeedbackRate     float64 `json:"feedback_rate"`
}

func mcpStatsDTO(s *db.StatsSummary) mcpStats {
	return mcpStats{
		Participants:     s.Participants,
		Answered:         s.Answered,
		ResponseRate:     db.ResponseRate(s.Participants, s.Answered),
		Answers:          s.Answers,
		Questions:        s.Questions,
		QA:               s.QA,
		Votes:            s.Votes,
		FeedbackAnswered: s.FeedbackAnswered,
		FeedbackRate:     db.ResponseRate(s.Participants, s.FeedbackAnswered),
	}
}

// ── Tool dispatch and implementations ──

func mcpCallTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	if mcpWriteTools[name] {
		if err := requireMCPAdmin(ctx); err != nil {
			auditMCP(ctx, name, rawArgs, "denied", err.Error(), 403)
			return nil, err
		}
	}
	result, err := mcpDispatchTool(ctx, name, rawArgs)
	if mcpWriteTools[name] {
		if err != nil {
			auditMCP(ctx, name, rawArgs, "failure", err.Error(), 400)
		} else {
			auditMCP(ctx, name, rawArgs, "success", "", 200)
		}
	}
	return result, err
}

func mcpDispatchTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	switch name {
	case "list_events":
		return mcpToolListEvents(rawArgs)
	case "get_event":
		return mcpToolGetEvent(rawArgs)
	case "get_event_stats":
		return mcpToolGetEventStats(rawArgs)
	case "list_questions":
		return mcpToolListQuestions(rawArgs)
	case "list_qa":
		return mcpToolListQA(rawArgs)
	case "list_presentations":
		return mcpToolListPresentations(rawArgs)
	case "create_event":
		return mcpToolCreateEvent(ctx, rawArgs)
	case "update_event":
		return mcpToolUpdateEvent(ctx, rawArgs)
	case "delete_event":
		return mcpToolDeleteEvent(ctx, rawArgs)
	case "create_question":
		return mcpToolCreateQuestion(ctx, rawArgs)
	case "update_question":
		return mcpToolUpdateQuestion(ctx, rawArgs)
	case "delete_question":
		return mcpToolDeleteQuestion(ctx, rawArgs)
	case "upload_question_media":
		return mcpToolUploadQuestionMedia(ctx, rawArgs)
	case "activate_question":
		return mcpToolActivateQuestion(ctx, rawArgs)
	case "close_question":
		return mcpToolCloseQuestion(ctx, rawArgs)
	case "update_qa":
		return mcpToolUpdateQA(ctx, rawArgs)
	case "delete_qa":
		return mcpToolDeleteQA(ctx, rawArgs)
	case "upload_presentation":
		return mcpToolUploadPresentation(ctx, rawArgs)
	case "delete_presentation":
		return mcpToolDeletePresentation(ctx, rawArgs)
	case "update_settings":
		return mcpToolUpdateSettings(ctx, rawArgs)
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}

func mcpToolListEvents(rawArgs json.RawMessage) (any, error) {
	var args struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", "all":
	case "draft", "live", "closed", "open":
	default:
		return nil, fmt.Errorf("status must be draft, live, closed, open, or all")
	}
	events, err := db.ListEvents()
	if err != nil {
		log.Printf("mcp: list_events: %v", err)
		return nil, fmt.Errorf("failed to query events")
	}
	filtered := make([]db.Event, 0, len(events))
	for i := range events {
		if status != "" && status != "all" && !strings.EqualFold(events[i].Status, status) {
			continue
		}
		filtered = append(filtered, events[i])
	}
	page, total, limit, offset := mcpPaginate(filtered, args.Limit, args.Offset)
	out := make([]mcpEvent, 0, len(page))
	for i := range page {
		out = append(out, mcpEventDTO(&page[i]))
	}
	return map[string]any{
		"events": out,
		"count":  len(out),
		"total":  total,
		"limit":  limit,
		"offset": offset,
	}, nil
}

func mcpToolGetEvent(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID   int64  `json:"id"`
		Code string `json:"code"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	return map[string]any{"event": mcpEventDTO(ev)}, nil
}

func mcpToolGetEventStats(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID   int64  `json:"id"`
		Code string `json:"code"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	summary, err := db.EventStats(ev.ID)
	if err != nil {
		log.Printf("mcp: get_event_stats %d: %v", ev.ID, err)
		return nil, fmt.Errorf("failed to load event stats")
	}
	questions, err := db.ListQuestions(ev.ID)
	if err != nil {
		log.Printf("mcp: get_event_stats questions %d: %v", ev.ID, err)
		return nil, fmt.Errorf("failed to load questions")
	}
	feedback, err := db.ListFeedbackQuestions(ev.ID)
	if err != nil {
		log.Printf("mcp: get_event_stats feedback %d: %v", ev.ID, err)
		return nil, fmt.Errorf("failed to load feedback questions")
	}
	qDTOs := make([]mcpQuestion, 0, len(questions))
	for i := range questions {
		qDTOs = append(qDTOs, mcpQuestionDTO(questions[i]))
	}
	fDTOs := make([]mcpQuestion, 0, len(feedback))
	for i := range feedback {
		fDTOs = append(fDTOs, mcpQuestionDTO(feedback[i]))
	}
	return map[string]any{
		"event":     mcpEventDTO(ev),
		"summary":   mcpStatsDTO(summary),
		"questions": qDTOs,
		"feedback":  fDTOs,
	}, nil
}

func mcpToolListQuestions(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID              int64  `json:"id"`
		Code            string `json:"code"`
		Status          string `json:"status"`
		IncludeFeedback bool   `json:"include_feedback"`
		Limit           int    `json:"limit"`
		Offset          int    `json:"offset"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", "all":
	case "draft", "live", "closed":
	default:
		return nil, fmt.Errorf("status must be draft, live, closed, or all")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	questions, err := db.ListQuestions(ev.ID)
	if err != nil {
		log.Printf("mcp: list_questions %d: %v", ev.ID, err)
		return nil, fmt.Errorf("failed to query questions")
	}
	if args.IncludeFeedback {
		feedback, err := db.ListFeedbackQuestions(ev.ID)
		if err != nil {
			log.Printf("mcp: list_questions feedback %d: %v", ev.ID, err)
			return nil, fmt.Errorf("failed to query feedback questions")
		}
		questions = append(questions, feedback...)
	}
	filtered := make([]db.Question, 0, len(questions))
	for i := range questions {
		if status != "" && status != "all" && !strings.EqualFold(questions[i].Status, status) {
			continue
		}
		filtered = append(filtered, questions[i])
	}
	page, total, limit, offset := mcpPaginate(filtered, args.Limit, args.Offset)
	out := make([]mcpQuestion, 0, len(page))
	for i := range page {
		out = append(out, mcpQuestionDTO(page[i]))
	}
	return map[string]any{
		"event":     mcpEventDTO(ev),
		"questions": out,
		"count":     len(out),
		"total":     total,
		"limit":     limit,
		"offset":    offset,
	}, nil
}

func mcpToolListQA(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID     int64  `json:"id"`
		Code   string `json:"code"`
		Status string `json:"status"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	status := strings.ToLower(strings.TrimSpace(args.Status))
	switch status {
	case "", "all":
	case "pending", "approved", "answered", "hidden":
	default:
		return nil, fmt.Errorf("status must be all, pending, approved, answered, or hidden")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	var rows []db.QAQuestion
	if status == "" || status == "all" {
		rows, err = db.ListQA(ev.ID)
	} else {
		rows, err = db.ListQA(ev.ID, status)
	}
	if err != nil {
		log.Printf("mcp: list_qa %d: %v", ev.ID, err)
		return nil, fmt.Errorf("failed to query qa")
	}
	page, total, limit, offset := mcpPaginate(rows, args.Limit, args.Offset)
	out := make([]mcpQA, 0, len(page))
	for i := range page {
		out = append(out, mcpQADTO(page[i]))
	}
	return map[string]any{
		"event":  mcpEventDTO(ev),
		"qa":     out,
		"count":  len(out),
		"total":  total,
		"limit":  limit,
		"offset": offset,
	}, nil
}

func mcpToolListPresentations(rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID     int64  `json:"id"`
		Code   string `json:"code"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
	}
	if err := decodeMCPArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	rows, err := db.ListPresentations(ev.ID)
	if err != nil {
		log.Printf("mcp: list_presentations %d: %v", ev.ID, err)
		return nil, fmt.Errorf("failed to query presentations")
	}
	page, total, limit, offset := mcpPaginate(rows, args.Limit, args.Offset)
	out := make([]mcpPresentation, 0, len(page))
	for i := range page {
		out = append(out, mcpPresentationDTO(page[i], ev.Code))
	}
	return map[string]any{
		"event":         mcpEventDTO(ev),
		"presentations": out,
		"count":         len(out),
		"total":         total,
		"limit":         limit,
		"offset":        offset,
	}, nil
}
