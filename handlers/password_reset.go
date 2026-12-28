package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"meetup/db"
)

var (
	rateMu   sync.Mutex
	rateHits = map[string][]time.Time{}
)

func checkRateLimit(ip string) bool {
	rateMu.Lock()
	defer rateMu.Unlock()
	now := time.Now()
	hits := rateHits[ip]
	var keep []time.Time
	for _, t := range hits {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= 5 {
		rateHits[ip] = keep
		return false
	}
	keep = append(keep, now)
	rateHits[ip] = keep
	return true
}

func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// ForgotPassword POST /api/auth/forgot {email|username}
func ForgotPassword(w http.ResponseWriter, r *http.Request) {
	if !checkRateLimit(clientIP(r)) {
		auditAuthAttempt(r, "", "password", "auth.password.reset_request", "user", "", "password reset request rate limited", map[string]any{"reason": "rate_limited"}, "denied", http.StatusTooManyRequests)
		jsonError(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Email    string `json:"email"`
		Username string `json:"username"`
	}
	if err := decodeJSON(r, &req); err != nil {
		// support raw string also
		auditAuthAttempt(r, "", "password", "auth.password.reset_request", "user", "", "password reset request with invalid body", map[string]any{"reason": "invalid_request"}, "failure", http.StatusBadRequest)
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}
	identifier := strings.TrimSpace(req.Email)
	if identifier == "" {
		identifier = strings.TrimSpace(req.Username)
	}
	// generic response always
	genericOK := func() {
		writeJSON(w, http.StatusOK, map[string]string{"message": "If an account exists, a reset email has been sent."})
	}
	if identifier == "" {
		auditAuthAttempt(r, "", "password", "auth.password.reset_request", "user", "", "password reset request without identifier", map[string]any{"reason": "missing_identifier"}, "failure", http.StatusOK)
		genericOK()
		return
	}
	user, err := db.GetUserByEmail(identifier)
	if err != nil {
		if err == sql.ErrNoRows {
			auditAuthAttempt(r, identifier, "password", "auth.password.reset_request", "user", "", "password reset requested for unknown identifier "+identifier, map[string]any{"reason": "unknown_identifier"}, "failure", http.StatusOK)
			genericOK()
			return
		}
		auditAuthAttempt(r, identifier, "password", "auth.password.reset_request", "user", "", "password reset lookup failed for "+identifier, map[string]any{"reason": "lookup_error"}, "failure", http.StatusOK)
		genericOK()
		return
	}
	if user == nil {
		auditAuthAttempt(r, identifier, "password", "auth.password.reset_request", "user", "", "password reset requested for unknown identifier "+identifier, map[string]any{"reason": "unknown_identifier"}, "failure", http.StatusOK)
		genericOK()
		return
	}
	// generate token
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		genericOK()
		return
	}
	token := hex.EncodeToString(b)
	h := hashToken(token)
	exp := time.Now().Add(time.Hour)
	_ = db.CreatePasswordResetToken(h, user.ID, exp)
	// determine recipient email
	to := user.Email
	if to == "" {
		to = user.Username
	}
	// if username is not an email, we still try but if no @, skip send but still generic ok
	if !strings.Contains(to, "@") {
		auditUser(r, user, "password", "auth.password.reset_request", "user", strconv.FormatInt(user.ID, 10), "password reset requested for "+user.Username+" (no email address on file)", map[string]any{"email_sent": false}, "success", http.StatusOK)
		genericOK()
		return
	}
	base := publicBaseURL(r.Host, "http")
	if r.TLS != nil {
		base = publicBaseURL(r.Host, "https")
	}
	// env PUBLIC_BASE_URL overrides
	// send async but ignore error for enumeration
	sendErr := SendPasswordResetEmail(to, token, base)
	auditUser(r, user, "password", "auth.password.reset_request", "user", strconv.FormatInt(user.ID, 10), "password reset requested for "+user.Username, map[string]any{"email_sent": sendErr == nil}, "success", http.StatusOK)
	genericOK()
}

// ResetPassword POST /api/auth/reset {token,password}
func ResetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		auditAuthAttempt(r, "", "password", "auth.password.reset", "user", "", "password reset with invalid body", map[string]any{"reason": "invalid_request"}, "failure", http.StatusBadRequest)
		jsonError(w, "invalid request", http.StatusBadRequest)
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		auditAuthAttempt(r, "", "password", "auth.password.reset", "user", "", "password reset without token", map[string]any{"reason": "missing_token"}, "failure", http.StatusBadRequest)
		jsonError(w, "token required", http.StatusBadRequest)
		return
	}
	if len(req.Password) < 8 {
		auditAuthAttempt(r, "", "password", "auth.password.reset", "user", "", "password reset rejected: weak password", map[string]any{"reason": "weak_password"}, "failure", http.StatusBadRequest)
		jsonError(w, "password must be at least 8 characters", http.StatusBadRequest)
		return
	}
	h := hashToken(req.Token)
	userID, _, err := db.GetValidPasswordResetToken(h)
	if err != nil {
		auditAuthAttempt(r, "", "password", "auth.password.reset", "user", "", "password reset with invalid or expired token", map[string]any{"reason": "invalid_token"}, "failure", http.StatusBadRequest)
		jsonError(w, "invalid or expired token", http.StatusBadRequest)
		return
	}
	user, _ := db.GetUserByID(userID)
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		auditUser(r, user, "password", "auth.password.reset", "user", strconv.FormatInt(userID, 10), "password reset failed for user #"+strconv.FormatInt(userID, 10), map[string]any{"reason": "internal_error"}, "failure", http.StatusInternalServerError)
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := db.UpdateUserPasswordHash(userID, string(hash)); err != nil {
		auditUser(r, user, "password", "auth.password.reset", "user", strconv.FormatInt(userID, 10), "password reset failed for user #"+strconv.FormatInt(userID, 10), map[string]any{"reason": "internal_error"}, "failure", http.StatusInternalServerError)
		jsonError(w, "internal error", http.StatusInternalServerError)
		return
	}
	_ = db.MarkPasswordResetTokenUsed(h)
	_ = db.DeletePasswordResetTokensForUser(userID)
	name := "user #" + strconv.FormatInt(userID, 10)
	if user != nil {
		name = user.Username
	}
	auditUser(r, user, "password", "auth.password.reset", "user", strconv.FormatInt(userID, 10), "password reset completed for "+name, nil, "success", http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ValidateResetToken GET /api/auth/reset/validate?token=...
func ValidateResetToken(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		jsonError(w, "token required", http.StatusBadRequest)
		return
	}
	h := hashToken(token)
	_, _, err := db.GetValidPasswordResetToken(h)
	if err != nil {
		jsonError(w, "invalid or expired token", http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"valid": true})
}
