package payments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Job leases a payment to one worker for submission or a status check.
type Job struct {
	ProviderKey string // the same payment ID on every attempt
	Customer    string
	Payee       string
	Currency    string
	AmountMinor int64
	Submit      bool // false means check status only
	lease       string
}

// Result records the provider's reply. Kind is Accepted, Settled, Returned,
// Rejected or one of the lookup results below.
type Result struct {
	Kind        string
	Currency    string // echoed by the provider for the four statuses
	AmountMinor int64
	Detail      string
}

const (
	ResultUnknown  = "unknown"   // timeout, transport failure or unusable answer
	ResultNotFound = "not_found" // the provider confirms it has no record of this request
	ResultNoLookup = "no_lookup" // no status lookup available
)

var ErrLeaseLost = errors.New("lease expired and was taken over; result dropped")

// Claim leases the next due job, or returns nil if none is ready.
// Save the intent to submit before calling the provider. After a crash, the next
// worker checks status first. During a pause, only status checks can run.
func (s *Store) Claim(ctx context.Context, lease time.Duration) (*Job, error) {
	var job *Job
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var paused bool
		if err := tx.QueryRow(ctx, `SELECT paused FROM pilot_control FOR SHARE`).Scan(&paused); err != nil {
			return err
		}
		p := &payment{}
		var token string
		err := tx.QueryRow(ctx, `
			SELECT p.id::text, customer, payee, currency, amount_minor, state, gen_random_uuid()::text
			FROM payments p JOIN outbox o ON o.payment_id = p.id
			WHERE closed_at IS NULL AND next_at <= now() AND (lease_until IS NULL OR lease_until < now())
			  AND NOT ($1 AND state = 'approved')
			ORDER BY next_at LIMIT 1 FOR UPDATE OF p, o SKIP LOCKED`, paused).
			Scan(&p.ID, &p.Customer, &p.Payee, &p.Currency, &p.AmountMinor, &p.State, &token)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		job = &Job{p.ID, p.Customer, p.Payee, p.Currency, p.AmountMinor, p.State == Approved, token}
		switch p.State {
		case Approved:
			err = p.to(ctx, tx, Submitting, "worker", "sending to the provider with key "+p.ID)
		case Submitting:
			err = p.to(ctx, tx, Unknown, "worker", "a previous worker stopped before recording the result; querying status")
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE outbox SET lease_token = $2, lease_until = now() + $3::interval,
			submissions = submissions + $4::int, checks = checks + 1 - $4::int WHERE payment_id = $1`,
			p.ID, token, lease, btoi(job.Submit))
		return err
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Record saves the result only if the lease still belongs to this worker.
// The delay between checks doubles from retry up to one minute.
func (s *Store) Record(ctx context.Context, job Job, r Result, retry time.Duration) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		p, err := lock(ctx, tx, job.ProviderKey)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE outbox SET lease_token = NULL, lease_until = NULL,
			next_at = now() + least($3::interval * power(2, least(checks, 10)), interval '1 minute')
			WHERE payment_id = $1 AND lease_token = $2`, p.ID, job.lease, retry)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLeaseLost
		}
		if !p.in(Submitting, Unknown, Accepted) {
			return nil // a provider event arrived before the reply
		}
		switch r.Kind {
		case ResultUnknown:
			if p.State == Submitting {
				return p.to(ctx, tx, Unknown, "worker", r.Detail)
			}
			return nil
		case ResultNotFound:
			if p.State == Accepted {
				return manual(ctx, tx, p, "the provider accepted this payment and now has no record of it")
			}
			// Reuse the same key. A paused pilot keeps the retry in the queue.
			if err := p.to(ctx, tx, Approved, "worker", "provider has no record; requeued with the same key"); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE outbox SET next_at = now() WHERE payment_id = $1`, p.ID)
			return err
		case ResultNoLookup:
			if p.State == Accepted { // already accepted, so wait for the event
				_, err := tx.Exec(ctx, `UPDATE outbox SET closed_at = now() WHERE payment_id = $1`, p.ID)
				return err
			}
			return manual(ctx, tx, p, r.Detail)
		}
		if r.Currency != p.Currency || r.AmountMinor != p.AmountMinor {
			return manual(ctx, tx, p, fmt.Sprintf("provider reports %s for %s %d, instruction is %s %d",
				r.Kind, r.Currency, r.AmountMinor, p.Currency, p.AmountMinor))
		}
		if r.Kind == Returned { // a return implies settlement even if the lookup omits it
			if reason, err := applyStatus(ctx, tx, p, Settled, "status lookup"); err != nil || reason != "" {
				return errors.Join(err, orNil(reason))
			}
		}
		reason, err := applyStatus(ctx, tx, p, r.Kind, "status "+r.Detail)
		return errors.Join(err, orNil(reason))
	})
}

func orNil(reason string) error {
	if reason == "" {
		return nil
	}
	return errors.New(reason)
}

// manual stops automatic delivery and asks a person to decide.
func manual(ctx context.Context, tx pgx.Tx, p *payment, why string) error {
	if err := closeAs(ctx, tx, p, ManualReview, "worker", why); err != nil {
		return err
	}
	return openException(ctx, tx, "manual_review", &p.ID, source{}, "manual/"+p.ID, map[string]any{"why": why})
}

func resolve(ctx context.Context, tx pgx.Tx, paymentID, kind string) error {
	_, err := tx.Exec(ctx, `UPDATE exceptions SET resolved_at = now()
		WHERE payment_id = $1 AND kind = $2 AND resolved_at IS NULL`, paymentID, kind)
	return err
}
