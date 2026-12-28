package handlers

import (
	"encoding/json"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"meetup/db"
	"meetup/qr"
)

// AnswerRequest is the body for SubmitAnswer.
type AnswerRequest struct {
	QuestionID int64  `json:"question_id"`
	Value      string `json:"value"`
}

// QARequest is the body for CreateQA.
type QARequest struct {
	Body   string `json:"body"`
	Author string `json:"author"`
}

// GetEvent returns the public event metadata.
// @Summary  Get event
// @Tags     public
// @Produce  json
// @Param    code path string true "Event code"
// @Success  200 {object} EventDTO
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code} [get]
func GetEvent(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	brand, _ := db.GetBranding()
	writeJSON(w, http.StatusOK, eventDTO(ev, brand))
}

// GetEventState returns the personalized event state.
// @Summary  Get event state
// @Tags     public
// @Produce  json
// @Param    code path string true "Event code"
// @Success  200 {object} StateDTO
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/state [get]
func GetEventState(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	pid := participantID(w, r, ev.ID)
	writeJSON(w, http.StatusOK, BuildState(ev, pid))
}

// EventStream streams personalized state via SSE.
// @Summary  Stream event state
// @Tags     public
// @Produce  text/event-stream
// @Description Server-sent events stream of personalized state. Each message is `event: state` with JSON StateDTO.
// @Param    code path string true "Event code"
// @Success  200 {string} string "text/event-stream"
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/stream [get]
func EventStream(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	// Read-only participant lookup: Set-Cookie cannot be delivered after SSE
	// headers flush, so creating a participant here would bind the stream to an
	// unreachable identity. The client fetches /state first, which creates it.
	var pid int64
	if c, err := r.Cookie(participantCookie); err == nil && c.Value != "" {
		if p, err := db.GetParticipantByToken(c.Value); err == nil && p.EventID == ev.ID {
			pid = p.ID
		}
	}
	code := ev.Code

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	ch, unsub := Broker.Subscribe(code)
	defer unsub()

	sendState := func() {
		state := BuildState(ev, pid)
		data, err := json.Marshal(state)
		if err != nil {
			log.Printf("sse marshal: %v", err)
			return
		}
		_, _ = w.Write([]byte("event: state\ndata: "))
		_, _ = w.Write(data)
		_, _ = w.Write([]byte("\n\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}

	sendState()

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
			// Re-fetch event to ensure fresh data (e.g. status changed); keep same ID.
			if fresh, err := db.GetEventByID(ev.ID); err == nil && fresh != nil {
				ev = fresh
			}
			sendState()
		case <-ticker.C:
			_, _ = w.Write([]byte(": heartbeat\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		case <-r.Context().Done():
			return
		}
	}
}

// SubmitAnswer records an answer for a live or feedback question.
// @Summary  Submit answer
// @Tags     public
// @Accept   json
// @Produce  json
// @Param    code path string true "Event code"
// @Param    body body AnswerRequest true "answer"
// @Success  200 {object} map[string]bool
// @Failure  400 {object} map[string]string
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/answers [post]
func SubmitAnswer(w http.ResponseWriter, r *http.Request) {
	if !AllowAnonymousWrite(r) {
		auditGuest(r, 0, "", "answer.submit", "question", "", "answer submission rate limited", map[string]any{"reason": "rate_limited"}, "denied", http.StatusTooManyRequests)
		jsonError(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		auditGuest(r, 0, "", "answer.submit", "event", r.PathValue("code"), "answer submitted for unknown event "+r.PathValue("code"), map[string]any{"reason": "event_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	var req AnswerRequest
	if err := decodeJSON(r, &req); err != nil {
		auditGuest(r, 0, "", "answer.submit", "question", "", "answer submission with invalid body for event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "reason": "invalid_request"}, "failure", http.StatusBadRequest)
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.QuestionID == 0 {
		auditGuest(r, 0, "", "answer.submit", "question", "", "answer submission without question_id for event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "reason": "missing_question_id"}, "failure", http.StatusBadRequest)
		jsonError(w, "question_id is required", http.StatusBadRequest)
		return
	}
	q, err := db.GetQuestion(req.QuestionID)
	if err != nil || q == nil {
		auditGuest(r, 0, "", "answer.submit", "question", strconv.FormatInt(req.QuestionID, 10), "answer submitted for unknown question #"+strconv.FormatInt(req.QuestionID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": req.QuestionID, "reason": "question_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "question not found", http.StatusNotFound)
		return
	}
	if q.EventID != ev.ID {
		auditGuest(r, 0, "", "answer.submit", "question", strconv.FormatInt(q.ID, 10), "answer submitted for question #"+strconv.FormatInt(q.ID, 10)+" outside event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": q.ID, "reason": "question_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "question not found", http.StatusNotFound)
		return
	}
	if q.Status != "live" && !q.IsFeedback {
		auditGuest(r, 0, "", "answer.submit", "question", strconv.FormatInt(q.ID, 10), "answer rejected: question #"+strconv.FormatInt(q.ID, 10)+" is not live in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": q.ID, "reason": "question_not_live"}, "failure", http.StatusBadRequest)
		jsonError(w, "question is not live", http.StatusBadRequest)
		return
	}
	val, err := db.ValidateAnswer(q.Kind, q.Options, req.Value)
	if err != nil {
		auditGuest(r, 0, "", "answer.submit", "question", strconv.FormatInt(q.ID, 10), "invalid answer for question #"+strconv.FormatInt(q.ID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": q.ID, "reason": "invalid_answer"}, "failure", http.StatusBadRequest)
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	pid := participantID(w, r, ev.ID)
	if pid == 0 {
		auditGuest(r, 0, "", "answer.submit", "question", strconv.FormatInt(q.ID, 10), "answer failed: could not identify participant for event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": q.ID, "reason": "participant_unknown"}, "failure", http.StatusBadRequest)
		jsonError(w, "could not identify participant", http.StatusBadRequest)
		return
	}
	if err := db.UpsertAnswer(q.ID, pid, val); err != nil {
		auditGuest(r, pid, "", "answer.submit", "question", strconv.FormatInt(q.ID, 10), "answer failed to save for question #"+strconv.FormatInt(q.ID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": q.ID, "reason": "save_failed"}, "failure", http.StatusInternalServerError)
		jsonError(w, "could not save answer", http.StatusInternalServerError)
		return
	}
	auditGuest(r, pid, "", "answer.submit", "question", strconv.FormatInt(q.ID, 10), "participant #"+strconv.FormatInt(pid, 10)+" answered question #"+strconv.FormatInt(q.ID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "question_id": q.ID, "question_kind": q.Kind, "value": truncateRunes(val, 500)}, "success", http.StatusOK)
	BroadcastEvent(ev.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ListPublicQA lists approved Q&A for the event.
// @Summary  List public Q&A
// @Tags     public
// @Produce  json
// @Param    code path string true "Event code"
// @Success  200 {array} QADTO
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/qa [get]
func ListPublicQA(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	pid := participantID(w, r, ev.ID)
	var rows []db.QAQuestion
	if pid != 0 {
		r2, err := db.ListQAForParticipant(ev.ID, pid)
		if err == nil {
			rows = r2
		} else {
			r2, _ := db.ListQA(ev.ID, "approved")
			rows = r2
		}
	} else {
		r2, _ := db.ListQA(ev.ID, "approved")
		rows = r2
	}
	if rows == nil {
		rows = []db.QAQuestion{}
	}
	out := make([]QADTO, 0, len(rows))
	for _, q := range rows {
		out = append(out, qaDTO(q))
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateQA submits a new Q&A question for moderation.
// @Summary  Create Q&A question
// @Tags     public
// @Accept   json
// @Produce  json
// @Param    code path string true "Event code"
// @Param    body body QARequest true "question"
// @Success  200 {object} map[string]any
// @Failure  400 {object} map[string]string
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/qa [post]
func CreateQA(w http.ResponseWriter, r *http.Request) {
	if !AllowAnonymousWrite(r) {
		auditGuest(r, 0, "", "qa.create", "qa", "", "Q&A submission rate limited", map[string]any{"reason": "rate_limited"}, "denied", http.StatusTooManyRequests)
		jsonError(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		auditGuest(r, 0, "", "qa.create", "event", r.PathValue("code"), "Q&A submitted for unknown event "+r.PathValue("code"), map[string]any{"reason": "event_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	var req QARequest
	if err := decodeJSON(r, &req); err != nil {
		auditGuest(r, 0, "", "qa.create", "qa", "", "Q&A submission with invalid body for event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "reason": "invalid_request"}, "failure", http.StatusBadRequest)
		jsonError(w, "invalid request body", http.StatusBadRequest)
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		auditGuest(r, 0, strings.TrimSpace(req.Author), "qa.create", "qa", "", "Q&A submission rejected: empty body in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "reason": "empty_body"}, "failure", http.StatusBadRequest)
		jsonError(w, "body is required", http.StatusBadRequest)
		return
	}
	if len([]rune(body)) > 500 {
		body = string([]rune(body)[:500])
	}
	author := strings.TrimSpace(req.Author)
	if len([]rune(author)) > 80 {
		author = string([]rune(author)[:80])
	}
	qa, err := db.CreateQA(ev.ID, body, author)
	if err != nil {
		auditGuest(r, participantIDFromCookie(r), author, "qa.create", "qa", "", "Q&A submission failed to save in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "reason": "save_failed"}, "failure", http.StatusInternalServerError)
		jsonError(w, "could not create question", http.StatusInternalServerError)
		return
	}
	who := author
	if who == "" {
		who = "anonymous"
	}
	auditGuest(r, participantIDFromCookie(r), author, "qa.create", "qa", strconv.FormatInt(qa.ID, 10), who+" submitted Q&A #"+strconv.FormatInt(qa.ID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "qa_id": qa.ID, "author": author, "body": body}, "success", http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]any{"id": qa.ID, "status": "pending"})
}

// VoteQA toggles a vote for a Q&A question.
// @Summary  Vote Q&A
// @Tags     public
// @Produce  json
// @Param    code path string true "Event code"
// @Param    id path int true "Q&A ID"
// @Success  200 {object} map[string]any
// @Failure  400 {object} map[string]string
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/qa/{id}/vote [post]
func VoteQA(w http.ResponseWriter, r *http.Request) {
	if !AllowAnonymousWrite(r) {
		auditGuest(r, 0, "", "qa.vote", "qa", r.PathValue("id"), "Q&A vote rate limited", map[string]any{"reason": "rate_limited"}, "denied", http.StatusTooManyRequests)
		jsonError(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		auditGuest(r, 0, "", "qa.vote", "event", r.PathValue("code"), "Q&A vote for unknown event "+r.PathValue("code"), map[string]any{"reason": "event_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	qaID := pathID(r, "id")
	if qaID == 0 {
		auditGuest(r, 0, "", "qa.vote", "qa", "", "Q&A vote with invalid qa id in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "reason": "invalid_qa_id"}, "failure", http.StatusBadRequest)
		jsonError(w, "invalid qa id", http.StatusBadRequest)
		return
	}
	qa, err := db.GetQA(qaID)
	if err != nil || qa == nil {
		auditGuest(r, 0, "", "qa.vote", "qa", strconv.FormatInt(qaID, 10), "Q&A vote for unknown Q&A #"+strconv.FormatInt(qaID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "qa_id": qaID, "reason": "qa_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "question not found", http.StatusNotFound)
		return
	}
	if qa.EventID != ev.ID {
		auditGuest(r, 0, "", "qa.vote", "qa", strconv.FormatInt(qaID, 10), "Q&A vote for Q&A #"+strconv.FormatInt(qaID, 10)+" outside event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "qa_id": qaID, "reason": "qa_not_found"}, "failure", http.StatusNotFound)
		jsonError(w, "question not found", http.StatusNotFound)
		return
	}
	pid := participantID(w, r, ev.ID)
	if pid == 0 {
		auditGuest(r, 0, "", "qa.vote", "qa", strconv.FormatInt(qaID, 10), "Q&A vote failed: could not identify participant in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "qa_id": qaID, "reason": "participant_unknown"}, "failure", http.StatusBadRequest)
		jsonError(w, "could not identify participant", http.StatusBadRequest)
		return
	}
	votes, voted, err := db.ToggleVote(qaID, pid)
	if err != nil {
		auditGuest(r, pid, "", "qa.vote", "qa", strconv.FormatInt(qaID, 10), "Q&A vote failed to save for Q&A #"+strconv.FormatInt(qaID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "qa_id": qaID, "reason": "save_failed"}, "failure", http.StatusInternalServerError)
		jsonError(w, "could not vote", http.StatusInternalServerError)
		return
	}
	verb := "voted for"
	if !voted {
		verb = "removed vote from"
	}
	auditGuest(r, pid, "", "qa.vote", "qa", strconv.FormatInt(qaID, 10), "participant #"+strconv.FormatInt(pid, 10)+" "+verb+" Q&A #"+strconv.FormatInt(qaID, 10)+" in event "+ev.Code, map[string]any{"event_id": ev.ID, "event_code": ev.Code, "qa_id": qaID, "votes": votes, "voted": voted}, "success", http.StatusOK)
	BroadcastEvent(ev.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "votes": votes, "voted": voted})
}

// ListPublicPresentations lists presentations for the event.
// @Summary  List presentations
// @Tags     public
// @Produce  json
// @Param    code path string true "Event code"
// @Success  200 {array} PresentationDTO
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/presentations [get]
func ListPublicPresentations(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	rows, err := db.ListPresentations(ev.ID)
	if err != nil {
		writeJSON(w, http.StatusOK, []PresentationDTO{})
		return
	}
	if rows == nil {
		rows = []db.Presentation{}
	}
	out := make([]PresentationDTO, 0, len(rows))
	for _, p := range rows {
		out = append(out, presentationDTO(p, ev.Code))
	}
	writeJSON(w, http.StatusOK, out)
}

// DownloadPresentation serves a presentation file as attachment.
// @Summary  Download presentation
// @Tags     public
// @Produce  octet-stream
// @Param    code path string true "Event code"
// @Param    id path int true "Presentation ID"
// @Success  200 {file} file
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/presentations/{id}/download [get]
func DownloadPresentation(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	pid := pathID(r, "id")
	if pid == 0 {
		jsonError(w, "presentation not found", http.StatusNotFound)
		return
	}
	p, err := db.GetPresentation(pid)
	if err != nil || p == nil {
		jsonError(w, "presentation not found", http.StatusNotFound)
		return
	}
	if p.EventID != ev.ID {
		jsonError(w, "presentation not found", http.StatusNotFound)
		return
	}
	fpath := filepath.Join(MediaDir, p.Filename)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": p.Filename}))
	http.ServeFile(w, r, fpath)
}

// ServeMedia serves uploaded question media inline from the media directory.
// @Summary  Get uploaded media
// @Tags     public
// @Param    name path string true "stored media file name"
// @Success  200 {file} file
// @Failure  404 {object} map[string]string
// @Router   /media/{name} [get]
func ServeMedia(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "..") {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	fpath := filepath.Join(MediaDir, name)
	info, err := os.Stat(fpath)
	if err != nil || info.IsDir() {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(name))
	if ctype == "" {
		f, err := os.Open(fpath)
		if err == nil {
			head := make([]byte, 512)
			n, _ := f.Read(head)
			f.Close()
			ctype = http.DetectContentType(head[:n])
		}
	}
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFile(w, r, fpath)
}

// EventQR returns a QR code PNG for the event join URL.
// @Summary  Get event QR code
// @Tags     public
// @Produce  png
// @Param    code path string true "Event code"
// @Success  200 {file} file
// @Failure  404 {object} map[string]string
// @Router   /api/events/{code}/qr.png [get]
func EventQR(w http.ResponseWriter, r *http.Request) {
	ev, err := eventByCode(r)
	if err != nil || ev == nil {
		jsonError(w, "event not found", http.StatusNotFound)
		return
	}
	base := os.Getenv("PUBLIC_BASE_URL")
	if base == "" {
		base = "http://localhost:6280"
	}
	base = strings.TrimRight(base, "/")
	payload := base + "/e/" + ev.Code
	png, err := qr.PNG(payload, 512)
	if err != nil {
		jsonError(w, "could not generate qr", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(png)
}

// PublicGetAnalyticsSettings returns public analytics settings.
// @Summary  Get analytics settings
// @Tags     public
// @Produce  json
// @Success  200 {object} AnalyticsDTO
// @Router   /api/settings/analytics [get]
func PublicGetAnalyticsSettings(w http.ResponseWriter, r *http.Request) {
	a, err := db.GetAnalyticsSettings()
	if err != nil {
		writeJSON(w, http.StatusOK, analyticsDTO(nil))
		return
	}
	writeJSON(w, http.StatusOK, analyticsDTO(a))
}
