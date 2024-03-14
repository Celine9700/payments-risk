package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"stablecoin-pilot/internal/money"
)

// Event is one signed provider notification.
type Event struct {
	EventID     string `json:"event_id"`
	ProviderKey string `json:"provider_key"`
	Type        string `json:"type"` // accepted, settled, returned or rejected
	Currency    string `json:"currency"`
	AmountMinor int64  `json:"amount_minor"`
}

func (e Event) validate() error {
	if !visible.MatchString(e.EventID) || !visible.MatchString(e.ProviderKey) {
		return refuse(http.StatusBadRequest, "invalid_event", "event_id and provider_key must be 1-128 visible ASCII characters")
	}
	switch e.Type {
	case Accepted, Settled, Returned, Rejected:
	default:
		return refuse(http.StatusBadRequest, "invalid_event", "unknown event type")
	}
	if err := money.Validate(e.Currency, e.AmountMinor); err != nil {
		return refuse(http.StatusBadRequest, "invalid_event", "%v", err)
	}
	return nil
}

// Outcomes of ApplyEvent.
const (
	EventApplied   = "applied"
	EventDuplicate = "duplicate"
	EventException = "exception"
)

// ApplyEvent saves the event and its effects together. It handles duplicates and
// out-of-order events, even when the worker is updating the same payment.
func (s *Store) ApplyEvent(ctx context.Context, provider string, e Event, raw []byte) (outcome string, err error) {
	if err := e.validate(); err != nil {
		return "", err
	}
	outcome = EventApplied
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Lock the payment first to keep the same lock order as the worker.
		p, err := lock(ctx, tx, e.ProviderKey)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		var pid *string
		if p != nil {
			pid = &p.ID
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO provider_events (provider, event_id, provider_key, payment_id, type, currency, amount_minor, raw)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`,
			provider, e.EventID, e.ProviderKey, pid, e.Type, e.Currency, e.AmountMinor, string(raw))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			outcome, err = s.repeated(ctx, tx, provider, e, raw)
			return err
		}
		ref := source{provider: &provider, eventID: &e.EventID}
		var reason string
		switch {
		case p == nil:
			outcome = EventException
			return openException(ctx, tx, "unmatched_event", nil, ref, "event/"+provider+"/"+e.EventID,
				map[string]any{"why": "no payment has this provider key", "received": e})
		case e.Currency != p.Currency || e.AmountMinor != p.AmountMinor:
			outcome = EventException
			return openException(ctx, tx, "amount_mismatch", pid, ref, "event/"+provider+"/"+e.EventID,
				map[string]any{"why": "event amount differs from the instruction", "instruction_currency": p.Currency,
					"instruction_amount_minor": p.AmountMinor, "received": e})
		default:
			reason, err = applyStatus(ctx, tx, p, e.Type, "event "+e.EventID)
		}
		if err != nil || reason == "" {
			return err
		}
		outcome = EventException
		return openException(ctx, tx, "unexpected_event", pid, ref, "event/"+provider+"/"+e.EventID,
			map[string]any{"why": reason, "received": e})
	})
	return outcome, err
}

// repeated ignores exact duplicates and flags an event ID reused with different data.
func (s *Store) repeated(ctx context.Context, tx pgx.Tx, provider string, e Event, raw []byte) (string, error) {
	first := Event{EventID: e.EventID}
	var pid *string
	err := tx.QueryRow(ctx, `SELECT provider_key, type, currency, amount_minor, payment_id::text
		FROM provider_events WHERE provider = $1 AND event_id = $2`, provider, e.EventID).
		Scan(&first.ProviderKey, &first.Type, &first.Currency, &first.AmountMinor, &pid)
	if err != nil {
		return "", err
	}
	if first == e {
		return EventDuplicate, nil
	}
	dedupe := fmt.Sprintf("contradiction/%s/%s/%s/%s/%s/%d", provider, e.EventID, e.ProviderKey, e.Type, e.Currency, e.AmountMinor)
	return EventException, openException(ctx, tx, "contradictory_event", pid, source{&provider, &e.EventID}, dedupe,
		map[string]any{"why": "the same event id arrived with different content", "first": first, "received": e, "received_raw": string(raw)})
}

// applyStatus updates a locked payment from an event or lookup. If the report conflicts
// with our records, it returns the reason and leaves the payment alone.
func applyStatus(ctx context.Context, tx pgx.Tx, p *payment, status, from string) (reason string, err error) {
	var sent bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM outbox WHERE payment_id = $1 AND submissions > 0)`, p.ID).Scan(&sent); err != nil {
		return "", err
	}
	if !sent {
		return "the provider reports " + status + " for a payment that was never submitted", nil
	}
	open := p.in(Approved, Submitting, Unknown, Accepted, ManualReview)
	switch status {
	case Accepted:
		if p.in(Accepted, Settled, Returned) {
			return "", nil
		}
		if !open {
			return "accepted after " + p.State, nil
		}
		if err := resolve(ctx, tx, p.ID, "manual_review"); err != nil {
			return "", err
		}
		return "", p.to(ctx, tx, Accepted, "provider", from)
	case Rejected:
		if p.State == Rejected {
			return "", nil
		}
		if !open {
			return "rejected after " + p.State, nil
		}
		if err := resolve(ctx, tx, p.ID, "manual_review"); err != nil {
			return "", err
		}
		return "", closeAs(ctx, tx, p, Rejected, "provider", from)
	case Settled:
		if p.in(Settled, Returned) {
			return "", nil
		}
		if !open {
			return "settled after " + p.State, nil
		}
		if err := post(ctx, tx, p, "settlement", from); err != nil {
			return "", err
		}
		if err := resolve(ctx, tx, p.ID, "manual_review"); err != nil {
			return "", err
		}
		if err := closeAs(ctx, tx, p, Settled, "provider", from); err != nil {
			return "", err
		}
		// The return arrived first. Now that settlement is on the books, apply the return.
		var early string
		err := tx.QueryRow(ctx, `SELECT event_id FROM provider_events WHERE payment_id = $1 AND type = 'returned'
			AND currency = $2 AND amount_minor = $3 ORDER BY received_at LIMIT 1`, p.ID, p.Currency, p.AmountMinor).Scan(&early)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE exceptions SET resolved_at = now()
			WHERE payment_id = $1 AND event_id = $2 AND kind = 'unexpected_event' AND resolved_at IS NULL`, p.ID, early); err != nil {
			return "", err
		}
		return applyStatus(ctx, tx, p, Returned, "event "+early)
	case Returned:
		if p.State == Returned {
			return "", nil
		}
		if p.State != Settled {
			return "returned before settlement", nil
		}
		if err := post(ctx, tx, p, "return", from); err != nil {
			return "", err
		}
		return "", p.to(ctx, tx, Returned, "provider", from)
	}
	return "", fmt.Errorf("unhandled provider status %q", status)
}

// closeAs stops the worker from checking this payment again.
func closeAs(ctx context.Context, tx pgx.Tx, p *payment, state, actor, from string) error {
	if err := p.to(ctx, tx, state, actor, from); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE outbox SET closed_at = now() WHERE payment_id = $1`, p.ID)
	return err
}

// post writes a debit and a credit. The unique (payment, effect) key aborts the
// transaction if we try to post the same movement twice.
func post(ctx context.Context, tx pgx.Tx, p *payment, effect, from string) error {
	debit, credit := "customer:"+p.Customer, "payee:"+p.Payee
	if effect == "return" {
		debit, credit = credit, debit
	}
	_, err := tx.Exec(ctx, `
		WITH e AS (
			INSERT INTO journal_entries (payment_id, effect, source, reverses)
			VALUES ($1, $2, $3, CASE WHEN $2 = 'return' THEN
				(SELECT id FROM journal_entries WHERE payment_id = $1 AND effect = 'settlement') END)
			RETURNING id)
		INSERT INTO journal_lines (entry_id, side, account, currency, amount_minor)
		SELECT id, 'debit', $4, $6, $7::bigint FROM e UNION ALL SELECT id, 'credit', $5, $6, $7::bigint FROM e`,
		p.ID, effect, from, debit, credit, p.Currency, p.AmountMinor)
	return err
}

type source struct{ provider, eventID *string }

func openException(ctx context.Context, tx pgx.Tx, kind string, paymentID *string, ref source, dedupe string, detail map[string]any) error {
	d, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO exceptions (dedupe_key, kind, payment_id, provider, event_id, detail)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (dedupe_key) DO NOTHING`, dedupe, kind, paymentID, ref.provider, ref.eventID, d)
	return err
}
