package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"stablecoin-pilot/internal/payments"
)

// Mock keeps one payment per key, even if the client asks a dozen times.
type Mock struct {
	EventURL   string        // where signed events go
	Secret     []byte        // signs events
	Delay      time.Duration // wait after accepting, before answering
	Duplicates int           // deliveries of each event
	NoLookup   bool          // refuse status queries

	mu       sync.Mutex
	payments map[string]*mockPayment
}

type mockPayment struct {
	Instruction
	status string
	posts  int
}

// Handler serves POST /payments and GET /payments/{key}. For demos, use
// POST /simulate/{key}/{settled|returned|rejected|contradiction}. The last option
// reuses a settlement event ID with a different amount.
func (m *Mock) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /payments", func(w http.ResponseWriter, r *http.Request) {
		var in Instruction
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&in); err != nil || in.Key == "" {
			answer(w, http.StatusBadRequest, Answer{Status: "invalid"})
			return
		}
		m.mu.Lock()
		if m.payments == nil {
			m.payments = map[string]*mockPayment{}
		}
		p := m.payments[in.Key]
		if p == nil {
			p = &mockPayment{Instruction: in, status: payments.Accepted}
			m.payments[in.Key] = p
		}
		p.posts++
		same, a := p.Instruction == in, Answer{p.status, p.Currency, p.AmountMinor}
		m.mu.Unlock()
		if !same {
			answer(w, http.StatusConflict, Answer{Status: "key_reused"})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(m.Delay):
		}
		answer(w, http.StatusOK, a)
	})
	mux.HandleFunc("GET /payments/{key}", func(w http.ResponseWriter, r *http.Request) {
		if m.NoLookup {
			answer(w, http.StatusNotImplemented, Answer{Status: "unsupported"})
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		p := m.payments[r.PathValue("key")]
		if p == nil {
			answer(w, http.StatusNotFound, Answer{Status: payments.ResultNotFound})
			return
		}
		w.Header().Set("X-Mock-Submissions", fmt.Sprint(p.posts))
		answer(w, http.StatusOK, Answer{p.status, p.Currency, p.AmountMinor})
	})
	mux.HandleFunc("POST /simulate/{key}/{status}", func(w http.ResponseWriter, r *http.Request) {
		status := r.PathValue("status")
		m.mu.Lock()
		p := m.payments[r.PathValue("key")]
		contradict := status == "contradiction"
		if contradict {
			status = payments.Settled
		}
		next := map[string]string{payments.Settled: payments.Accepted, payments.Rejected: payments.Accepted, payments.Returned: payments.Settled}
		if p == nil || next[status] == "" || (contradict && p.status != payments.Settled) || (p.status != next[status] && p.status != status) {
			m.mu.Unlock()
			answer(w, http.StatusConflict, Answer{Status: "invalid_transition"})
			return
		}
		p.status = status
		e := payments.Event{EventID: "evt-" + status + "-" + p.Key, ProviderKey: p.Key, Type: status, Currency: p.Currency, AmountMinor: p.AmountMinor}
		if contradict {
			e.AmountMinor++
		}
		m.mu.Unlock()
		for range max(1, m.Duplicates) {
			if err := m.Send(r.Context(), e); err != nil {
				slog.Error("event delivery failed", "err", err)
				answer(w, http.StatusBadGateway, Answer{Status: "delivery_failed"})
				return
			}
		}
		answer(w, http.StatusOK, Answer{status, p.Currency, p.AmountMinor})
	})
	return mux
}

// Send signs and delivers one event.
func (m *Mock) Send(ctx context.Context, e payments.Event) error {
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.EventURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set(payments.SignatureHeader, payments.Sign(m.Secret, body))
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("event receiver answered HTTP %d", resp.StatusCode)
	}
	return nil
}

func answer(w http.ResponseWriter, status int, a Answer) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(a); err != nil {
		slog.Warn("mock provider: client went away", "err", err)
	}
}
