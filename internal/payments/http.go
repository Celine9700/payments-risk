package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"stablecoin-pilot/internal/strictjson"
)

const maxBody = 16 << 10

// SignatureHeader carries the hex HMAC-SHA256 of the raw event body.
const SignatureHeader = "X-Provider-Signature"

func Sign(secret, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Handler serves /v1. Only the named provider should have the shared webhook secret.
// Add rate limits before accepting requests from outside this machine.
func (s *Store) Handler(provider string, webhookSecret []byte) http.Handler {
	mux := http.NewServeMux()
	session := func(f func(http.ResponseWriter, *http.Request, Identity, []byte) error) http.HandlerFunc {
		return handle(func(w http.ResponseWriter, r *http.Request, body []byte) error {
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				return refuse(http.StatusUnauthorized, "unauthenticated", "a valid test session is required")
			}
			who, err := s.Authenticate(r.Context(), token)
			if err != nil {
				return err
			}
			return f(w, r, who, body)
		})
	}
	mux.HandleFunc("POST /v1/payments", session(func(w http.ResponseWriter, r *http.Request, who Identity, body []byte) error {
		var req Request
		if err := strictjson.Decode(body, &req); err != nil {
			return refuse(http.StatusBadRequest, "invalid_request", "%v", err)
		}
		keys := r.Header.Values("Idempotency-Key")
		if len(keys) != 1 {
			return refuse(http.StatusBadRequest, "invalid_key", "exactly one Idempotency-Key header is required")
		}
		id, created, err := s.Create(r.Context(), who, keys[0], req)
		if err != nil {
			return err
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		return s.reply(w, r.Context(), who, id, status)
	}))
	mux.HandleFunc("GET /v1/payments/{id}", session(func(w http.ResponseWriter, r *http.Request, who Identity, _ []byte) error {
		return s.reply(w, r.Context(), who, r.PathValue("id"), http.StatusOK)
	}))
	mux.HandleFunc("POST /v1/payments/{id}/approvals", session(func(w http.ResponseWriter, r *http.Request, who Identity, body []byte) error {
		// The session tells us who is voting. Reject every field in the approval body.
		if len(body) > 0 {
			if err := strictjson.Decode(body, &struct{}{}); err != nil {
				return refuse(http.StatusBadRequest, "invalid_request", "%v", err)
			}
		}
		if err := s.Approve(r.Context(), who, r.PathValue("id")); err != nil {
			return err
		}
		return s.reply(w, r.Context(), who, r.PathValue("id"), http.StatusOK)
	}))
	mux.HandleFunc("PUT /v1/pilot/pause", session(func(w http.ResponseWriter, r *http.Request, who Identity, body []byte) error {
		var req struct {
			Paused bool   `json:"paused"`
			Reason string `json:"reason"`
		}
		if err := strictjson.Decode(body, &req); err != nil {
			return refuse(http.StatusBadRequest, "invalid_request", "%v", err)
		}
		req.Reason = strings.TrimSpace(req.Reason)
		if req.Reason == "" || len(req.Reason) > 500 || strings.ContainsRune(req.Reason, 0) {
			return refuse(http.StatusBadRequest, "invalid_request", "reason must be 1-500 bytes")
		}
		if !who.CanOperate {
			return refuse(http.StatusForbidden, "forbidden", "only an operator can pause or resume the pilot")
		}
		err := pgx.BeginFunc(r.Context(), s.DB, func(tx pgx.Tx) error {
			return SetPaused(r.Context(), tx, who.ID, req.Paused, req.Reason, nil)
		})
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, req)
	}))
	mux.HandleFunc("POST /v1/provider/events", handle(func(w http.ResponseWriter, r *http.Request, body []byte) error {
		if !hmac.Equal([]byte(r.Header.Get(SignatureHeader)), []byte(Sign(webhookSecret, body))) {
			return refuse(http.StatusUnauthorized, "bad_signature", "event signature does not verify")
		}
		var e Event
		if err := strictjson.Decode(body, &e); err != nil {
			return refuse(http.StatusBadRequest, "invalid_event", "%v", err)
		}
		outcome, err := s.ApplyEvent(r.Context(), provider, e, body)
		if err != nil {
			return err
		}
		slog.Info("provider event", "event_id", e.EventID, "type", e.Type, "key", e.ProviderKey, "outcome", outcome)
		return writeJSON(w, http.StatusOK, map[string]string{"outcome": outcome})
	}))
	return mux
}

func (s *Store) reply(w http.ResponseWriter, ctx context.Context, who Identity, id string, status int) error {
	v, err := s.Get(ctx, who, id)
	if err != nil {
		return err
	}
	return writeJSON(w, status, v)
}

// handle limits the request size and sends errors in the API's JSON format.
func handle(f func(http.ResponseWriter, *http.Request, []byte) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			err = refuse(http.StatusBadRequest, "invalid_request", "body is unreadable or larger than %d bytes", maxBody)
		} else {
			err = f(w, r, body)
		}
		if err == nil {
			return
		}
		var e *Error
		if !errors.As(err, &e) {
			slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
			e = &Error{http.StatusInternalServerError, "internal", "internal error"}
		}
		if err := writeJSON(w, e.Status, map[string]any{"error": map[string]string{"code": e.Code, "message": e.Message}}); err != nil {
			slog.Error("write failed", "err", err)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if _, err := w.Write(append(b, '\n')); err != nil {
		slog.Warn("client went away", "err", err)
	}
	return nil
}
