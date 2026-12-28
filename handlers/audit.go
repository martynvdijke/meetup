package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"meetup/db"
)

// ── Client IP resolution ──

// trustedProxy reports whether ip is an allowed proxy hop whose forwarding
// headers may be believed. TRUSTED_PROXIES is a comma-separated list of IPs
// and CIDRs. When unset, loopback and private/link-local addresses (the
// typical local nginx / Docker bridge) are trusted and public peers are not,
// so a public client can never spoof X-Forwarded-For.
func trustedProxy(ip net.IP) bool {
	if ip == nil {
		return false
	}
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES"))
	if raw == "" {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			if _, cidr, err := net.ParseCIDR(part); err == nil && cidr.Contains(ip) {
				return true
			}
			continue
		}
		if p := net.ParseIP(part); p != nil && p.Equal(ip) {
			return true
		}
	}
	return false
}

// clientIP returns the effective client address. X-Forwarded-For is only
// consulted when the direct peer is a trusted proxy, and then the chain is
// walked from right to left to find the first untrusted address.
func clientIP(r *http.Request) string {
	remote := r.RemoteAddr
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	remote = strings.Trim(remote, "[]")
	remoteIP := net.ParseIP(remote)
	if remoteIP == nil || !trustedProxy(remoteIP) {
		return remote
	}
	xff := r.Header.Get("X-Forwarded-For")
	if strings.TrimSpace(xff) == "" {
		return remote
	}
	parts := strings.Split(xff, ",")
	fallback := ""
	for i := len(parts) - 1; i >= 0; i-- {
		cand := strings.TrimSpace(parts[i])
		if cand == "" {
			continue
		}
		ip := net.ParseIP(cand)
		if ip == nil {
			continue
		}
		fallback = ip.String()
		if !trustedProxy(ip) {
			return ip.String()
		}
	}
	if fallback != "" {
		return fallback
	}
	return remote
}

// User-Agent capture is bounded to avoid unbounded storage.
const maxUserAgentLen = 256

func requestUserAgent(r *http.Request) string {
	if r == nil {
		return ""
	}
	ua := strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return -1
		}
		return c
	}, r.Header.Get("User-Agent"))
	return truncateRunes(strings.TrimSpace(ua), maxUserAgentLen)
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return string(rs[:max])
}

// ── Audit helpers ──

type auditCtxKey struct{}

// auditMarker is shared between the fallback middleware and explicit audit
// calls within one request so a request is never logged twice.
type auditMarker struct {
	recorded bool
}

func markAudited(ctx context.Context) {
	if m, ok := ctx.Value(auditCtxKey{}).(*auditMarker); ok && m != nil {
		m.recorded = true
	}
}

// requestActor resolves the acting principal from the request context.
func requestActor(r *http.Request) (actorType, actorID, username, role, authMethod string) {
	if p, ok := mcpPrincipalFromContext(r.Context()); ok {
		id := p.Username
		if id == "" {
			id = "mcp"
		}
		return "api_token", id, id, p.Role, "bearer"
	}
	u := currentUser(r)
	if u == nil {
		u = sessionUser(r)
	}
	if u != nil {
		at := "user"
		if u.Role == "admin" {
			at = "admin"
		}
		return at, strconv.FormatInt(u.ID, 10), u.Username, u.Role, "session"
	}
	return "anonymous", "", "", "", "none"
}

// auditEntry stores a prepared entry, filling IP/UA and marking the request.
func recordAuditEntry(r *http.Request, e db.AuditEntry) {
	if e.IP == "" && r != nil {
		e.IP = clientIP(r)
	}
	if e.UserAgent == "" && r != nil {
		e.UserAgent = requestUserAgent(r)
	}
	e.UserAgent = truncateRunes(e.UserAgent, maxUserAgentLen)
	if e.ActorUsername != "" && !strings.Contains(e.Summary, e.ActorUsername) {
		e.Summary = e.ActorUsername + " " + e.Summary
	}
	e.Summary = truncateRunes(e.Summary, 500)
	e.ActorUsername = truncateRunes(e.ActorUsername, 200)
	e.ActorID = truncateRunes(e.ActorID, 100)
	if r != nil {
		markAudited(r.Context())
	}
	if _, err := db.RecordAudit(e); err != nil {
		log.Printf("audit: %v", err)
	}
}

func auditMeta(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// auditRequest records an action attributed to the request's authenticated
// actor (or anonymous when there is none).
func auditRequest(r *http.Request, action, entityType, entityID, summary string, meta any, outcome string, status int) {
	at, aid, uname, role, method := requestActor(r)
	recordAuditEntry(r, db.AuditEntry{
		ActorType:     at,
		ActorID:       aid,
		ActorUsername: uname,
		ActorRole:     role,
		AuthMethod:    method,
		Action:        action,
		EntityType:    entityType,
		EntityID:      entityID,
		Summary:       summary,
		Metadata:      auditMeta(meta),
		Outcome:       outcome,
		HTTPStatus:    status,
	})
}

// auditUser records an action for an explicit user (e.g. login where the
// request is not authenticated yet).
func auditUser(r *http.Request, u *db.User, authMethod, action, entityType, entityID, summary string, meta any, outcome string, status int) {
	e := db.AuditEntry{
		ActorType:  "anonymous",
		AuthMethod: authMethod,
		Action:     action,
		EntityType: entityType,
		EntityID:   entityID,
		Summary:    summary,
		Metadata:   auditMeta(meta),
		Outcome:    outcome,
		HTTPStatus: status,
	}
	if u != nil {
		e.ActorType = "user"
		if u.Role == "admin" {
			e.ActorType = "admin"
		}
		e.ActorID = strconv.FormatInt(u.ID, 10)
		e.ActorUsername = u.Username
		e.ActorRole = u.Role
	}
	recordAuditEntry(r, e)
}

// auditAuthAttempt records an unauthenticated authentication attempt (login,
// setup, OIDC callback, password reset) with the attempted identifier and the
// method being attempted.
func auditAuthAttempt(r *http.Request, username, authMethod, action, entityType, entityID, summary string, meta any, outcome string, status int) {
	recordAuditEntry(r, db.AuditEntry{
		ActorType:     "anonymous",
		ActorUsername: username,
		AuthMethod:    authMethod,
		Action:        action,
		EntityType:    entityType,
		EntityID:      entityID,
		Summary:       summary,
		Metadata:      auditMeta(meta),
		Outcome:       outcome,
		HTTPStatus:    status,
	})
}

// auditGuest records an anonymous/participant action.
func auditGuest(r *http.Request, participantID int64, author, action, entityType, entityID, summary string, meta any, outcome string, status int) {
	e := db.AuditEntry{
		ActorType:  "anonymous",
		AuthMethod: "guest",
		Action:     action,
		EntityType: entityType,
		EntityID:   entityID,
		Summary:    summary,
		Metadata:   auditMeta(meta),
		Outcome:    outcome,
		HTTPStatus: status,
	}
	if participantID > 0 {
		e.ActorType = "guest"
		e.ActorID = strconv.FormatInt(participantID, 10)
	}
	e.ActorUsername = author
	recordAuditEntry(r, e)
}

func isMutatingMethod(m string) bool {
	switch m {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// auditRouteTemplate turns a concrete API path into a stable template by
// replacing numeric / UUID-like segments with {id}.
func auditRouteTemplate(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	for i, p := range parts {
		if p == "" {
			continue
		}
		if _, err := strconv.ParseInt(p, 10, 64); err == nil {
			parts[i] = "{id}"
			continue
		}
		if len(p) >= 16 && strings.Count(p, "-") >= 2 {
			parts[i] = "{id}"
		}
	}
	return "/" + strings.Join(parts, "/")
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wrote {
		s.status = code
		s.wrote = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wrote {
		s.status = http.StatusOK
		s.wrote = true
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// AuditMiddleware guarantees every mutating API request leaves an audit row.
// Explicit handler calls mark the request; if a mutating request reaches the
// end without an explicit record, a generic http.<method>.<route> row is
// written with the resolved actor, client IP and response status.
func AuditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := &auditMarker{}
		r = r.WithContext(context.WithValue(r.Context(), auditCtxKey{}, m))
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		// /api/mcp write tools record explicit per-tool rows; its read-only POST
		// calls must not produce fallback audit noise.
		if !m.recorded && isMutatingMethod(r.Method) && strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/mcp" {
			status := rec.status
			if !rec.wrote {
				status = http.StatusOK
			}
			outcome := "success"
			if status >= 400 {
				outcome = "failure"
				if status == http.StatusForbidden || status == http.StatusUnauthorized {
					outcome = "denied"
				}
			}
			at, aid, uname, role, method := requestActor(r)
			route := auditRouteTemplate(r.URL.Path)
			recordAuditEntry(r, db.AuditEntry{
				ActorType:     at,
				ActorID:       aid,
				ActorUsername: uname,
				ActorRole:     role,
				AuthMethod:    method,
				Action:        "http." + strings.ToLower(r.Method) + "." + route,
				EntityType:    "route",
				EntityID:      route,
				Summary:       r.Method + " " + r.URL.Path + " -> " + strconv.Itoa(status),
				Metadata:      auditMeta(map[string]any{"method": r.Method, "path": r.URL.Path, "route": route, "status": status}),
				Outcome:       outcome,
				HTTPStatus:    status,
			})
		}
	})
}

// ── Admin query API ──

func parseAuditTime(s string, endOfDay bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if len(s) == 10 {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return time.Time{}, err
		}
		if endOfDay {
			return t.Add(24*time.Hour - time.Nanosecond), nil
		}
		return t, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
	}
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// AdminListAudit serves GET /api/admin/audit with filtering and pagination.
// @Summary  List audit log
// @Tags     admin
// @Produce  json
// @Security CookieAuth
// @Success  200 {object} map[string]any
// @Router   /api/admin/audit [get]
func AdminListAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := db.AuditFilter{
		Actor:      q.Get("actor"),
		Action:     q.Get("action"),
		EntityType: q.Get("entity_type"),
		EntityID:   q.Get("entity_id"),
		IP:         q.Get("ip"),
		Outcome:    q.Get("status"),
	}
	if f.Outcome == "" {
		f.Outcome = q.Get("outcome")
	}
	if f.Actor == "" {
		f.Actor = q.Get("username")
	}
	var err error
	if f.From, err = parseAuditTime(q.Get("from"), false); err != nil {
		jsonError(w, "invalid from (want YYYY-MM-DD or RFC3339)", http.StatusBadRequest)
		return
	}
	if f.To, err = parseAuditTime(q.Get("to"), true); err != nil {
		jsonError(w, "invalid to (want YYYY-MM-DD or RFC3339)", http.StatusBadRequest)
		return
	}
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			jsonError(w, "invalid limit", http.StatusBadRequest)
			return
		}
		f.Limit = n
	}
	if v := strings.TrimSpace(q.Get("offset")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			jsonError(w, "invalid offset", http.StatusBadRequest)
			return
		}
		f.Offset = n
	}
	entries, total, err := db.ListAudit(f)
	if err != nil {
		jsonError(w, "failed to list audit log", http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []db.AuditEntry{}
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": entries,
		"total":   total,
		"limit":   limit,
		"offset":  f.Offset,
	})
}

// ── MCP context plumbing ──

type auditRequestCtxKey struct{}

// withAuditRequest carries the HTTP request so context-only code paths (MCP
// tool dispatch) can audit with the real client IP and actor.
func withAuditRequest(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, auditRequestCtxKey{}, r)
}

func auditRequestFromCtx(ctx context.Context) *http.Request {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(auditRequestCtxKey{}).(*http.Request)
	return r
}

// mcpAuditTarget derives a safe entity reference and metadata allow-list from
// MCP tool arguments. Binary payloads (content_base64) are never included.
func mcpAuditTarget(tool string, rawArgs json.RawMessage) (string, string, map[string]any) {
	meta := map[string]any{}
	var args map[string]any
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &args)
	}
	for k, v := range args {
		if k == "content_base64" {
			continue
		}
		switch tv := v.(type) {
		case string:
			meta[k] = truncateRunes(tv, 200)
		case float64, bool:
			meta[k] = tv
		}
	}
	entityType := "event"
	if strings.HasPrefix(tool, "update_settings") {
		entityType = "settings"
		return entityType, "settings", meta
	}
	for _, key := range []struct{ arg, typ string }{
		{"question_id", "question"},
		{"qa_id", "qa"},
		{"presentation_id", "presentation"},
	} {
		if v, ok := args[key.arg]; ok && v != nil {
			return key.typ, strings.TrimSpace(jsonNumberOrString(v)), meta
		}
	}
	for _, k := range []string{"event_id", "code", "id"} {
		if v, ok := args[k]; ok && v != nil {
			return entityType, strings.TrimSpace(jsonNumberOrString(v)), meta
		}
	}
	return entityType, "", meta
}

func jsonNumberOrString(v any) string {
	switch tv := v.(type) {
	case string:
		return tv
	case float64:
		return strconv.FormatInt(int64(tv), 10)
	default:
		b, _ := json.Marshal(tv)
		return string(b)
	}
}

func auditMCP(ctx context.Context, tool string, rawArgs json.RawMessage, outcome, errMsg string, status int) {
	r := auditRequestFromCtx(ctx)
	et, eid, meta := mcpAuditTarget(tool, rawArgs)
	if errMsg != "" {
		meta["error"] = truncateRunes(errMsg, 200)
	}
	action := "mcp." + tool
	summary := "mcp token executed " + tool
	if eid != "" {
		summary += " on " + et + " #" + eid
	}
	if outcome != "success" {
		summary += " (" + outcome + ")"
	}
	e := db.AuditEntry{
		ActorType:     "api_token",
		ActorID:       "mcp",
		ActorUsername: "mcp",
		ActorRole:     "admin",
		AuthMethod:    "bearer",
		Action:        action,
		EntityType:    et,
		EntityID:      eid,
		Summary:       summary,
		Metadata:      auditMeta(meta),
		Outcome:       outcome,
		HTTPStatus:    status,
	}
	recordAuditEntry(r, e)
}
