package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"meetup/db"
)

// Write-capable MCP tools.
//
// The single MEETUP_MCP_TOKEN bearer token is an operator credential and maps
// to a synthetic admin principal, exactly like the admin API session guard.
// Every write tool checks that admin principal before touching the database;
// the read tools stay available to the same bearer token. Anonymous
// participant flows (answers, Q&A submissions, votes), mail/SMTP secrets, the
// test-email action and credential-bearing OTel settings are intentionally not
// exposed.

type mcpPrincipalCtxKey struct{}

type mcpPrincipal struct {
	Username string
	Role     string
}

func withMCPPrincipal(ctx context.Context, p mcpPrincipal) context.Context {
	return context.WithValue(ctx, mcpPrincipalCtxKey{}, p)
}

func mcpPrincipalFromContext(ctx context.Context) (mcpPrincipal, bool) {
	if ctx == nil {
		return mcpPrincipal{}, false
	}
	p, ok := ctx.Value(mcpPrincipalCtxKey{}).(mcpPrincipal)
	return p, ok
}

// requireMCPAdmin enforces the admin scope on write tools. It is deliberately
// independent from cookie sessions: only MCPAuth may inject an admin principal.
func requireMCPAdmin(ctx context.Context) error {
	p, ok := mcpPrincipalFromContext(ctx)
	if !ok || p.Role != "admin" {
		return fmt.Errorf("forbidden: admin scope required")
	}
	return nil
}

var mcpWriteTools = map[string]bool{
	"create_event":          true,
	"update_event":          true,
	"delete_event":          true,
	"create_question":       true,
	"update_question":       true,
	"delete_question":       true,
	"upload_question_media": true,
	"activate_question":     true,
	"close_question":        true,
	"update_qa":             true,
	"delete_qa":             true,
	"upload_presentation":   true,
	"delete_presentation":   true,
	"update_settings":       true,
}

// decodeMCPWriteArgs is the strict variant of decodeMCPArgs used by writes:
// unknown fields are rejected so a caller cannot smuggle unsupported settings
// (for example SMTP or OTel secrets) into a write tool.
func decodeMCPWriteArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid tool arguments: %v", err)
	}
	return nil
}

func mcpEventPropsWith(extra map[string]any) map[string]any {
	props := mcpEventRefProps()
	for k, v := range extra {
		props[k] = v
	}
	return props
}

func mcpBoolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func mcpStringProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func mcpIntIDProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "description": desc}
}

func mcpStringArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string"},
		"description": desc,
	}
}

func mcpWriteToolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "create_event",
			"description": "Create a meetup event. A unique code is generated from the name when code is omitted or already taken.",
			"inputSchema": mcpInputSchema(map[string]any{
				"name":        mcpStringProp("Event name (required)."),
				"code":        mcpStringProp("Optional desired event code, e.g. demo-night-abc1."),
				"description": mcpStringProp("Optional event description."),
				"event_date":  mcpStringProp("Optional event date, e.g. 2026-12-01."),
			}, "name"),
		},
		{
			"name":        "update_event",
			"description": "Update an event's name, description, date, status, feedback flag or code. Identify the event with id or code; use new_code to change the code.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"name":          mcpStringProp("New event name (must not be empty)."),
				"description":   mcpStringProp("New description."),
				"event_date":    mcpStringProp("New event date, e.g. 2026-12-01."),
				"status":        map[string]any{"type": "string", "enum": []string{"draft", "live", "closed", "open"}, "description": "New event status."},
				"feedback_open": mcpBoolProp("Whether the feedback form is open."),
				"new_code":      mcpStringProp("New unique event code (optional)."),
			})),
		},
		{
			"name":        "delete_event",
			"description": "Delete an event and its questions, answers, Q&A and presentations. Identify the event with id or code.",
			"inputSchema": mcpInputSchema(mcpEventRefProps()),
		},
		{
			"name":        "create_question",
			"description": "Create a question on an event. Kinds: poll, multi, ranking, yesno, rating, nps, open, wordcloud. Options are required for choice kinds.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"kind":         map[string]any{"type": "string", "enum": []string{"poll", "multi", "ranking", "yesno", "rating", "nps", "open", "wordcloud"}, "description": "Question kind (default poll)."},
				"mode":         map[string]any{"type": "string", "enum": []string{"live", "form"}, "description": "Question mode (default live)."},
				"prompt":       mcpStringProp("Question prompt (required)."),
				"options":      mcpStringArrayProp("Answer options (at least 2 for poll, multi and ranking; max 10 for ranking)."),
				"position":     map[string]any{"type": "integer", "minimum": 0, "description": "Sort position; 0 appends after existing questions."},
				"show_results": mcpBoolProp("Whether audience sees results (default true)."),
				"is_feedback":  mcpBoolProp("Whether this is a feedback-form question (default false)."),
				"media_url":    mcpStringProp("Optional prompt media URL: /media/<name> from upload_question_media or an http(s) URL."),
				"media_type":   map[string]any{"type": "string", "enum": []string{"image", "video"}, "description": "Prompt media type; required when media_url is set."},
			}), "prompt"),
		},
		{
			"name":        "update_question",
			"description": "Update fields of an existing question on an event: prompt, kind, mode, options, position, status, show_results, is_feedback, media_url and media_type.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"question_id":  mcpIntIDProp("Question ID (required)."),
				"prompt":       mcpStringProp("New prompt."),
				"kind":         map[string]any{"type": "string", "enum": []string{"poll", "multi", "ranking", "yesno", "rating", "nps", "open", "wordcloud"}, "description": "New question kind."},
				"mode":         map[string]any{"type": "string", "enum": []string{"live", "form"}, "description": "New question mode."},
				"options":      mcpStringArrayProp("New answer options."),
				"position":     map[string]any{"type": "integer", "minimum": 0, "description": "New sort position."},
				"status":       map[string]any{"type": "string", "enum": []string{"draft", "live", "closed"}, "description": "New question status."},
				"show_results": mcpBoolProp("Whether audience sees results."),
				"is_feedback":  mcpBoolProp("Whether this is a feedback-form question."),
				"media_url":    mcpStringProp("New prompt media URL, or empty to clear."),
				"media_type":   map[string]any{"type": "string", "enum": []string{"image", "video"}, "description": "New prompt media type."},
			}), "question_id"),
		},
		{
			"name":        "delete_question",
			"description": "Delete a question from an event, including its answers and statistics.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"question_id": mcpIntIDProp("Question ID (required)."),
			}), "question_id"),
		},
		{
			"name":        "upload_question_media",
			"description": "Upload an image or video for use as question prompt media. Send the file base64-encoded; the returned /media/... URL can be passed as media_url to create_question or update_question.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"filename":       mcpStringProp("Original filename including extension (used to detect media type)."),
				"content_base64": mcpStringProp("Base64-encoded file content (required)."),
			}), "filename", "content_base64"),
		},
		{
			"name":        "activate_question",
			"description": "Make a question the live active question of its event; any other live question of the event is closed.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"question_id": mcpIntIDProp("Question ID to activate (required)."),
			}), "question_id"),
		},
		{
			"name":        "close_question",
			"description": "Close a question on its event so audience can no longer answer it.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"question_id": mcpIntIDProp("Question ID to close (required)."),
			}), "question_id"),
		},
		{
			"name":        "update_qa",
			"description": "Moderate an audience Q&A entry by setting its status to approved, hidden or answered.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"qa_id":  mcpIntIDProp("Q&A entry ID (required)."),
				"status": map[string]any{"type": "string", "enum": []string{"approved", "hidden", "answered"}, "description": "New moderation status (required)."},
			}), "qa_id", "status"),
		},
		{
			"name":        "delete_qa",
			"description": "Delete an audience Q&A entry from an event.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"qa_id": mcpIntIDProp("Q&A entry ID (required)."),
			}), "qa_id"),
		},
		{
			"name":        "upload_presentation",
			"description": "Upload a presentation file to an event. Send the file base64-encoded. The stored filename is sanitized to its base name and served from /media; the returned download URL is on the event.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"title":          mcpStringProp("Optional presentation title (defaults to filename)."),
				"speaker":        mcpStringProp("Optional speaker name."),
				"filename":       mcpStringProp("Original filename including extension (required)."),
				"content_base64": mcpStringProp("Base64-encoded file content (required)."),
			}), "filename", "content_base64"),
		},
		{
			"name":        "delete_presentation",
			"description": "Delete a presentation from an event and remove its stored file.",
			"inputSchema": mcpInputSchema(mcpEventPropsWith(map[string]any{
				"presentation_id": mcpIntIDProp("Presentation ID (required)."),
			}), "presentation_id"),
		},
		{
			"name":        "update_settings",
			"description": "Update safe non-secret site settings: branding and public analytics configuration. Email/SMTP credentials and OTel headers are not exposed by MCP.",
			"inputSchema": mcpInputSchema(map[string]any{
				"brand":            map[string]any{"type": "string", "maxLength": 200, "description": "Site/event brand text."},
				"umami_script_url": map[string]any{"type": "string", "maxLength": 2048, "description": "Public analytics script URL (http or https), or empty to clear."},
				"umami_website_id": map[string]any{"type": "string", "maxLength": 200, "description": "Public analytics website ID, or empty to clear."},
				"tracking_enabled": mcpBoolProp("Whether public analytics tracking is enabled."),
			}),
		},
	}
}

// ── Event writes ──

func mcpToolCreateEvent(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Name        string `json:"name"`
		Code        string `json:"code"`
		Description string `json:"description"`
		EventDate   string `json:"event_date"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	args.Name = strings.TrimSpace(args.Name)
	args.Code = strings.TrimSpace(args.Code)
	if args.Name == "" {
		return nil, fmt.Errorf("name is required")
	}
	code := args.Code
	if code == "" {
		code = genCode(args.Name)
	} else {
		exists, _ := db.EventCodeExists(code)
		if exists {
			code = genCode(args.Name)
		}
	}
	for {
		exists, _ := db.EventCodeExists(code)
		if !exists {
			break
		}
		code = genCode(args.Name)
	}
	ev, err := db.CreateEvent(args.Name, code, args.Description, args.EventDate)
	if err != nil {
		return nil, fmt.Errorf("failed to create event")
	}
	return map[string]any{"event": mcpEventDTO(ev)}, nil
}

func mcpToolUpdateEvent(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID           int64   `json:"id"`
		Code         string  `json:"code"`
		Name         *string `json:"name"`
		Description  *string `json:"description"`
		EventDate    *string `json:"event_date"`
		Status       *string `json:"status"`
		FeedbackOpen *bool   `json:"feedback_open"`
		NewCode      *string `json:"new_code"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	existing, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	if args.Status != nil {
		s := strings.TrimSpace(*args.Status)
		switch s {
		case "draft", "live", "closed", "open":
		default:
			return nil, fmt.Errorf("status must be draft, live, closed, or open")
		}
		fields["status"] = s
	}
	if args.Name != nil {
		s := strings.TrimSpace(*args.Name)
		if s == "" {
			return nil, fmt.Errorf("name is required")
		}
		fields["name"] = s
	}
	if args.Description != nil {
		fields["description"] = *args.Description
	}
	if args.EventDate != nil {
		fields["event_date"] = *args.EventDate
	}
	if args.FeedbackOpen != nil {
		fields["feedback_open"] = *args.FeedbackOpen
	}
	newCode := ""
	codeChanged := false
	if args.NewCode != nil {
		newCode = strings.TrimSpace(*args.NewCode)
		if newCode != "" && newCode != existing.Code {
			exists, _ := db.EventCodeExists(newCode)
			if exists {
				return nil, fmt.Errorf("code already exists")
			}
			codeChanged = true
		}
	}
	if codeChanged {
		if _, err := db.DB.Exec("UPDATE events SET code=? WHERE id=?", newCode, existing.ID); err != nil {
			return nil, fmt.Errorf("failed to update event")
		}
	}
	if len(fields) > 0 {
		if _, err := db.UpdateEvent(existing.ID, fields); err != nil {
			return nil, fmt.Errorf("failed to update event")
		}
	}
	ev, err := db.GetEventByID(existing.ID)
	if err != nil || ev == nil {
		return nil, fmt.Errorf("event with id %d not found", existing.ID)
	}
	BroadcastEvent(ev.ID)
	return map[string]any{"event": mcpEventDTO(ev)}, nil
}

func mcpToolDeleteEvent(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID   int64  `json:"id"`
		Code string `json:"code"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	if err := db.DeleteEvent(ev.ID); err != nil {
		return nil, fmt.Errorf("failed to delete event")
	}
	return map[string]any{"deleted": true, "id": ev.ID, "code": ev.Code}, nil
}

// ── Question writes ──

func mcpToolCreateQuestion(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID          int64    `json:"id"`
		Code        string   `json:"code"`
		Kind        string   `json:"kind"`
		Mode        string   `json:"mode"`
		Prompt      string   `json:"prompt"`
		Options     []string `json:"options"`
		Position    int      `json:"position"`
		ShowResults *bool    `json:"show_results"`
		IsFeedback  *bool    `json:"is_feedback"`
		MediaURL    string   `json:"media_url"`
		MediaType   string   `json:"media_type"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(args.Kind)
	if kind == "" {
		kind = "poll"
	}
	mode := strings.TrimSpace(args.Mode)
	if mode == "" {
		mode = "live"
	}
	if mode != "live" && mode != "form" {
		return nil, fmt.Errorf("mode must be live or form")
	}
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return nil, fmt.Errorf("prompt is required")
	}
	var opts []string
	for _, o := range args.Options {
		o = strings.TrimSpace(o)
		if o != "" {
			opts = append(opts, o)
		}
	}
	if opts == nil {
		opts = []string{}
	}
	if err := validateQuestionShape(kind, opts); err != nil {
		return nil, err
	}
	if err := validateQuestionMedia(args.MediaURL, args.MediaType); err != nil {
		return nil, err
	}
	position := args.Position
	if position < 0 {
		return nil, fmt.Errorf("position must be non-negative")
	}
	if position == 0 {
		existing, _ := db.ListQuestions(ev.ID)
		fb, _ := db.ListFeedbackQuestions(ev.ID)
		position = len(existing) + len(fb) + 1
	}
	showResults := true
	if args.ShowResults != nil {
		showResults = *args.ShowResults
	}
	isFeedback := false
	if args.IsFeedback != nil {
		isFeedback = *args.IsFeedback
	}
	q, err := db.CreateQuestion(ev.ID, kind, mode, prompt, opts, isFeedback, showResults, position, strings.TrimSpace(args.MediaURL), strings.TrimSpace(args.MediaType))
	if err != nil {
		return nil, fmt.Errorf("failed to create question")
	}
	BroadcastEvent(ev.ID)
	return map[string]any{"question": mcpQuestionDTO(*q)}, nil
}

func mcpToolUpdateQuestion(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID          int64     `json:"id"`
		Code        string    `json:"code"`
		QuestionID  int64     `json:"question_id"`
		Prompt      *string   `json:"prompt"`
		Kind        *string   `json:"kind"`
		Mode        *string   `json:"mode"`
		Options     *[]string `json:"options"`
		Position    *int      `json:"position"`
		Status      *string   `json:"status"`
		ShowResults *bool     `json:"show_results"`
		IsFeedback  *bool     `json:"is_feedback"`
		MediaURL    *string   `json:"media_url"`
		MediaType   *string   `json:"media_type"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.QuestionID <= 0 {
		return nil, fmt.Errorf("question_id must be a positive integer")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	q, err := db.GetQuestion(args.QuestionID)
	if err != nil || q == nil {
		return nil, fmt.Errorf("question with id %d not found", args.QuestionID)
	}
	if q.EventID != ev.ID {
		return nil, fmt.Errorf("question does not belong to event")
	}
	fields := map[string]any{}
	if args.Prompt != nil {
		s := strings.TrimSpace(*args.Prompt)
		if s == "" {
			return nil, fmt.Errorf("prompt is required")
		}
		fields["prompt"] = s
	}
	effKind := q.Kind
	if args.Kind != nil {
		k := strings.TrimSpace(*args.Kind)
		if !db.ValidQuestionKind(k) {
			return nil, fmt.Errorf("unknown question kind")
		}
		fields["kind"] = k
		effKind = k
	}
	if args.Mode != nil {
		m := strings.TrimSpace(*args.Mode)
		if m != "live" && m != "form" {
			return nil, fmt.Errorf("mode must be live or form")
		}
		fields["mode"] = m
	}
	effOpts := q.Options
	if args.Options != nil {
		trimmed := make([]string, 0, len(*args.Options))
		for _, o := range *args.Options {
			o = strings.TrimSpace(o)
			if o != "" {
				trimmed = append(trimmed, o)
			}
		}
		fields["options"] = trimmed
		effOpts = trimmed
	}
	if args.Position != nil {
		if *args.Position < 0 {
			return nil, fmt.Errorf("position must be non-negative")
		}
		fields["position"] = *args.Position
	}
	if args.Status != nil {
		s := strings.TrimSpace(*args.Status)
		switch s {
		case "draft", "live", "closed":
		default:
			return nil, fmt.Errorf("status must be draft, live, or closed")
		}
		fields["status"] = s
	}
	if args.ShowResults != nil {
		fields["show_results"] = *args.ShowResults
	}
	if args.IsFeedback != nil {
		fields["is_feedback"] = *args.IsFeedback
	}
	effMediaURL := q.MediaURL
	if args.MediaURL != nil {
		s := strings.TrimSpace(*args.MediaURL)
		fields["media_url"] = s
		effMediaURL = s
	}
	effMediaType := q.MediaType
	if args.MediaType != nil {
		s := strings.TrimSpace(*args.MediaType)
		fields["media_type"] = s
		effMediaType = s
	}
	if err := validateQuestionShape(effKind, effOpts); err != nil {
		return nil, err
	}
	if err := validateQuestionMedia(effMediaURL, effMediaType); err != nil {
		return nil, err
	}
	if effMediaURL == "" {
		fields["media_type"] = ""
	}
	updated, err := db.UpdateQuestion(q.ID, fields)
	if err != nil {
		return nil, fmt.Errorf("failed to update question")
	}
	BroadcastEvent(ev.ID)
	return map[string]any{"question": mcpQuestionDTO(*updated)}, nil
}

func mcpToolDeleteQuestion(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID         int64  `json:"id"`
		Code       string `json:"code"`
		QuestionID int64  `json:"question_id"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.QuestionID <= 0 {
		return nil, fmt.Errorf("question_id must be a positive integer")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	q, err := db.GetQuestion(args.QuestionID)
	if err != nil || q == nil {
		return nil, fmt.Errorf("question with id %d not found", args.QuestionID)
	}
	if q.EventID != ev.ID {
		return nil, fmt.Errorf("question does not belong to event")
	}
	if err := db.DeleteQuestion(q.ID); err != nil {
		return nil, fmt.Errorf("failed to delete question")
	}
	BroadcastEvent(ev.ID)
	return map[string]any{"deleted": true, "id": q.ID, "event_id": ev.ID}, nil
}

func mcpDecodeBase64Content(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("content_base64 is required")
	}
	if data, err := base64.StdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	if data, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return data, nil
	}
	return nil, fmt.Errorf("content_base64 must be valid base64")
}

func mcpToolUploadQuestionMedia(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID            int64  `json:"id"`
		Code          string `json:"code"`
		Filename      string `json:"filename"`
		ContentBase64 string `json:"content_base64"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	filename := strings.TrimSpace(args.Filename)
	if filename == "" {
		return nil, fmt.Errorf("filename is required")
	}
	if _, err := (mcpEventRef{ID: args.ID, Code: args.Code}).resolve(); err != nil {
		return nil, err
	}
	data, err := mcpDecodeBase64Content(args.ContentBase64)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("file is empty")
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	info, ok := questionMediaTypes[sniffMediaBytes(head, filepath.Base(filename))]
	if !ok {
		return nil, fmt.Errorf("unsupported media type (images: jpeg, png, gif, webp, avif; videos: mp4, webm, mov)")
	}
	limit := int64(maxImageMediaBytes)
	if info.Kind == "video" {
		limit = maxVideoMediaBytes
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s uploads are limited to %d MB", info.Kind, limit>>20)
	}
	if err := os.MkdirAll(MediaDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to store media")
	}
	stored := uuid.NewString() + info.Ext
	if err := os.WriteFile(filepath.Join(MediaDir, stored), data, 0o644); err != nil {
		return nil, fmt.Errorf("failed to store media")
	}
	return map[string]any{"media": MediaDTO{
		URL:       "/media/" + stored,
		MediaType: info.Kind,
		Filename:  filename,
		Size:      int64(len(data)),
	}}, nil
}

func mcpToolActivateQuestion(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	return mcpToolQuestionStatus(rawArgs, true)
}

func mcpToolCloseQuestion(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	return mcpToolQuestionStatus(rawArgs, false)
}

func mcpToolQuestionStatus(rawArgs json.RawMessage, activate bool) (any, error) {
	var args struct {
		ID         int64  `json:"id"`
		Code       string `json:"code"`
		QuestionID int64  `json:"question_id"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.QuestionID <= 0 {
		return nil, fmt.Errorf("question_id must be a positive integer")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	q, err := db.GetQuestion(args.QuestionID)
	if err != nil || q == nil {
		return nil, fmt.Errorf("question with id %d not found", args.QuestionID)
	}
	if q.EventID != ev.ID {
		return nil, fmt.Errorf("question does not belong to event")
	}
	if activate {
		if err := db.ActivateQuestion(ev.ID, q.ID); err != nil {
			return nil, fmt.Errorf("failed to activate question")
		}
	} else {
		if err := db.CloseQuestion(ev.ID, q.ID); err != nil {
			return nil, fmt.Errorf("failed to close question")
		}
	}
	BroadcastEvent(ev.ID)
	updated, err := db.GetQuestion(q.ID)
	if err != nil || updated == nil {
		return nil, fmt.Errorf("failed to load question")
	}
	return map[string]any{"question": mcpQuestionDTO(*updated)}, nil
}

// ── Q&A writes ──

func mcpToolUpdateQA(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID     int64  `json:"id"`
		Code   string `json:"code"`
		QAID   int64  `json:"qa_id"`
		Status string `json:"status"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.QAID <= 0 {
		return nil, fmt.Errorf("qa_id must be a positive integer")
	}
	status := strings.TrimSpace(args.Status)
	switch status {
	case "approved", "hidden", "answered":
	default:
		return nil, fmt.Errorf("status must be approved, hidden, or answered")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	existing, err := db.GetQA(args.QAID)
	if err != nil || existing == nil {
		return nil, fmt.Errorf("qa entry with id %d not found", args.QAID)
	}
	if existing.EventID != ev.ID {
		return nil, fmt.Errorf("qa entry does not belong to event")
	}
	if err := db.UpdateQAStatus(existing.ID, status); err != nil {
		return nil, fmt.Errorf("failed to update qa")
	}
	updated, err := db.GetQA(existing.ID)
	if err != nil || updated == nil {
		return nil, fmt.Errorf("failed to load qa entry")
	}
	BroadcastEvent(ev.ID)
	return map[string]any{"qa": mcpQADTO(*updated)}, nil
}

func mcpToolDeleteQA(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID   int64  `json:"id"`
		Code string `json:"code"`
		QAID int64  `json:"qa_id"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.QAID <= 0 {
		return nil, fmt.Errorf("qa_id must be a positive integer")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	existing, err := db.GetQA(args.QAID)
	if err != nil || existing == nil {
		return nil, fmt.Errorf("qa entry with id %d not found", args.QAID)
	}
	if existing.EventID != ev.ID {
		return nil, fmt.Errorf("qa entry does not belong to event")
	}
	if err := db.DeleteQA(existing.ID); err != nil {
		return nil, fmt.Errorf("failed to delete qa")
	}
	BroadcastEvent(ev.ID)
	return map[string]any{"deleted": true, "id": existing.ID, "event_id": ev.ID}, nil
}

// ── Presentation writes ──

func mcpToolUploadPresentation(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID            int64  `json:"id"`
		Code          string `json:"code"`
		Title         string `json:"title"`
		Speaker       string `json:"speaker"`
		Filename      string `json:"filename"`
		ContentBase64 string `json:"content_base64"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	filename := strings.TrimSpace(args.Filename)
	if filename == "" {
		return nil, fmt.Errorf("filename is required")
	}
	origName := filepath.Base(filename)
	if origName == "" || origName == "." || origName == string(filepath.Separator) {
		return nil, fmt.Errorf("invalid filename")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	data, err := mcpDecodeBase64Content(args.ContentBase64)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("file is empty")
	}
	if err := os.MkdirAll(MediaDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to store file")
	}
	storedName := uuid.NewString() + filepath.Ext(origName)
	dest := filepath.Join(MediaDir, storedName)
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return nil, fmt.Errorf("failed to store file")
	}
	title := strings.TrimSpace(args.Title)
	if title == "" {
		title = origName
	}
	p, err := db.CreatePresentation(ev.ID, title, strings.TrimSpace(args.Speaker), origName, int64(len(data)))
	if err != nil {
		_ = os.Remove(dest)
		return nil, fmt.Errorf("failed to create presentation")
	}
	if p.Filename != storedName {
		if _, err := db.DB.Exec("UPDATE presentations SET filename=? WHERE id=?", storedName, p.ID); err != nil {
			_ = db.DeletePresentation(p.ID)
			_ = os.Remove(dest)
			return nil, fmt.Errorf("failed to create presentation")
		}
		p.Filename = storedName
	}
	dto := mcpPresentationDTO(*p, ev.Code)
	dto.Filename = origName
	dto.Size = int64(len(data))
	return map[string]any{"presentation": dto}, nil
}

func mcpToolDeletePresentation(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		ID             int64  `json:"id"`
		Code           string `json:"code"`
		PresentationID int64  `json:"presentation_id"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.PresentationID <= 0 {
		return nil, fmt.Errorf("presentation_id must be a positive integer")
	}
	ev, err := mcpEventRef{ID: args.ID, Code: args.Code}.resolve()
	if err != nil {
		return nil, err
	}
	p, err := db.GetPresentation(args.PresentationID)
	if err != nil || p == nil {
		return nil, fmt.Errorf("presentation with id %d not found", args.PresentationID)
	}
	if p.EventID != ev.ID {
		return nil, fmt.Errorf("presentation does not belong to event")
	}
	if err := db.DeletePresentation(p.ID); err != nil {
		return nil, fmt.Errorf("failed to delete presentation")
	}
	_ = os.Remove(filepath.Join(MediaDir, filepath.Base(p.Filename)))
	return map[string]any{"deleted": true, "id": p.ID, "event_id": ev.ID}, nil
}

// ── Safe settings write ──

func mcpToolUpdateSettings(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Brand           *string `json:"brand"`
		UmamiScriptURL  *string `json:"umami_script_url"`
		UmamiWebsiteID  *string `json:"umami_website_id"`
		TrackingEnabled *bool   `json:"tracking_enabled"`
	}
	if err := decodeMCPWriteArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.Brand == nil && args.UmamiScriptURL == nil && args.UmamiWebsiteID == nil && args.TrackingEnabled == nil {
		return nil, fmt.Errorf("no settings provided")
	}
	if args.Brand != nil && len(*args.Brand) > 200 {
		return nil, fmt.Errorf("brand must be at most 200 characters")
	}
	// Validate every requested field before applying any of them, so a bad
	// value later in the payload does not leave a partial update behind.
	analyticsTouched := args.UmamiScriptURL != nil || args.UmamiWebsiteID != nil || args.TrackingEnabled != nil
	var scriptURL, websiteID string
	var enabled bool
	if analyticsTouched {
		current, err := db.GetAnalyticsSettings()
		if err != nil || current == nil {
			return nil, fmt.Errorf("failed to load settings")
		}
		scriptURL = current.UmamiScriptURL
		websiteID = current.UmamiWebsiteID
		enabled = current.TrackingEnabled
		if args.UmamiScriptURL != nil {
			scriptURL = strings.TrimSpace(*args.UmamiScriptURL)
			if len(scriptURL) > 2048 {
				return nil, fmt.Errorf("umami_script_url must be at most 2048 characters")
			}
			if scriptURL != "" {
				u, err := url.Parse(scriptURL)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					return nil, fmt.Errorf("umami_script_url must be an http(s) url")
				}
			}
		}
		if args.UmamiWebsiteID != nil {
			websiteID = strings.TrimSpace(*args.UmamiWebsiteID)
			if len(websiteID) > 200 {
				return nil, fmt.Errorf("umami_website_id must be at most 200 characters")
			}
		}
		if args.TrackingEnabled != nil {
			enabled = *args.TrackingEnabled
		}
	}
	if args.Brand != nil {
		if err := db.UpdateBranding(*args.Brand); err != nil {
			return nil, fmt.Errorf("failed to update settings")
		}
	}
	if analyticsTouched {
		if err := db.UpdateAnalyticsSettings(scriptURL, websiteID, enabled); err != nil {
			return nil, fmt.Errorf("failed to update settings")
		}
	}
	brand, _ := db.GetBranding()
	analytics, _ := db.GetAnalyticsSettings()
	return map[string]any{
		"brand":     brand,
		"analytics": analyticsDTO(analytics),
	}, nil
}
