// Package payments is the only place that changes payment state.
package payments

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"stablecoin-pilot/internal/money"
)

const (
	PendingApproval = "pending_approval"
	Approved        = "approved"   // queued for delivery
	Submitting      = "submitting" // the worker may have reached the provider
	Unknown         = "unknown"    // the worker must ask the provider before resending
	Accepted        = "accepted"
	Settled         = "settled"
	Returned        = "returned"
	Rejected        = "rejected"
	ManualReview    = "manual_review"
)

const requiredApprovals = 2

type Store struct{ DB *pgxpool.Pool }

// Error is a refusal that is safe to show to the caller.
type Error struct {
	Status        int
	Code, Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func refuse(status int, code, format string, args ...any) error {
	return &Error{status, code, fmt.Sprintf(format, args...)}
}

var errNotFound = &Error{http.StatusNotFound, "not_found", "no such payment"}

type Identity struct {
	ID, Institution                  string
	CanCreate, CanReview, CanOperate bool
}

// Authenticate gets the caller's identity from the test session token alone.
func (s *Store) Authenticate(ctx context.Context, token string) (Identity, error) {
	var id Identity
	hash := sha256.Sum256([]byte(token))
	err := s.DB.QueryRow(ctx, `
		SELECT i.id, i.institution, can_create, can_review, can_operate
		FROM sessions s JOIN identities i ON i.id = s.identity
		WHERE token_hash = $1 AND expires_at > now()`, hash[:]).
		Scan(&id.ID, &id.Institution, &id.CanCreate, &id.CanReview, &id.CanOperate)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, refuse(http.StatusUnauthorized, "unauthenticated", "a valid test session is required")
	}
	return id, err
}

type Request struct {
	Institution string `json:"institution"`
	Customer    string `json:"customer"`
	Payee       string `json:"payee"`
	Currency    string `json:"currency"`
	AmountMinor int64  `json:"amount_minor"`
}

var (
	party   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	visible = regexp.MustCompile(`^[!-~]{1,128}$`)
	uuidRE  = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// normalize prepares the request for storage with its key, or returns a 400 error.
func (r Request) normalize() (Request, error) {
	r.Institution = strings.TrimSpace(r.Institution)
	r.Customer = strings.TrimSpace(r.Customer)
	r.Payee = strings.TrimSpace(r.Payee)
	r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
	for name, v := range map[string]string{"institution": r.Institution, "customer": r.Customer, "payee": r.Payee} {
		if !party.MatchString(v) {
			return r, refuse(http.StatusBadRequest, "invalid_request", "%s must be 1-64 letters, digits, '.', '_' or '-'", name)
		}
	}
	if r.Customer == r.Payee {
		return r, refuse(http.StatusBadRequest, "invalid_request", "customer and payee must differ")
	}
	if err := money.Validate(r.Currency, r.AmountMinor); err != nil {
		return r, refuse(http.StatusBadRequest, "invalid_amount", "%v", err)
	}
	return r, nil
}

// Create saves a payment or returns the original if the key and payment fields match.
func (s *Store) Create(ctx context.Context, who Identity, key string, req Request) (id string, created bool, err error) {
	if !who.CanCreate {
		return "", false, refuse(http.StatusForbidden, "forbidden", "this identity cannot create payments")
	}
	if !visible.MatchString(key) {
		return "", false, refuse(http.StatusBadRequest, "invalid_key", "Idempotency-Key must be 1-128 visible ASCII characters")
	}
	if req, err = req.normalize(); err != nil {
		return "", false, err
	}
	if req.Institution != who.Institution {
		return "", false, refuse(http.StatusForbidden, "forbidden", "this session belongs to another institution")
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// The shared lock keeps the pause flag steady between this check and the insert.
		var paused bool
		if err := tx.QueryRow(ctx, `SELECT paused FROM pilot_control FOR SHARE`).Scan(&paused); err != nil {
			return err
		}
		if !paused {
			err := tx.QueryRow(ctx, `
				INSERT INTO payments (institution, idem_key, customer, payee, currency, amount_minor, created_by)
				VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (institution, idem_key) DO NOTHING RETURNING id::text`,
				req.Institution, key, req.Customer, req.Payee, req.Currency, req.AmountMinor, who.ID).Scan(&id)
			if err == nil {
				created = true
				return addHistory(ctx, tx, id, nil, PendingApproval, who.ID, "instruction received")
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		old := Request{Institution: req.Institution}
		err := tx.QueryRow(ctx, `SELECT id::text, customer, payee, currency, amount_minor
			FROM payments WHERE institution = $1 AND idem_key = $2`, req.Institution, key).
			Scan(&id, &old.Customer, &old.Payee, &old.Currency, &old.AmountMinor)
		switch {
		case errors.Is(err, pgx.ErrNoRows): // only reachable while paused
			return refuse(http.StatusLocked, "pilot_paused", "the pilot is paused; new submissions are blocked")
		case err != nil:
			return err
		case old != req:
			return refuse(http.StatusConflict, "idempotency_conflict", "this key was used with different payment fields")
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return id, created, nil
}

// Approve records one vote. When a second reviewer agrees, the same transaction
// marks the payment approved and queues it for delivery.
func (s *Store) Approve(ctx context.Context, who Identity, id string) error {
	if !who.CanReview {
		return refuse(http.StatusForbidden, "forbidden", "this identity cannot review payments")
	}
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		p, err := lock(ctx, tx, id)
		if err != nil {
			return err
		}
		if p.Institution != who.Institution {
			return errNotFound
		}
		if p.CreatedBy == who.ID {
			return refuse(http.StatusForbidden, "creator_cannot_approve", "the creator cannot approve this payment")
		}
		if p.State != PendingApproval {
			return refuse(http.StatusConflict, "not_pending", "payment is %s", p.State)
		}
		_, err = tx.Exec(ctx, `INSERT INTO approvals (payment_id, creator, reviewer) VALUES ($1,$2,$3)`, p.ID, p.CreatedBy, who.ID)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return refuse(http.StatusConflict, "already_approved", "this reviewer has already approved")
		}
		if err != nil {
			return err
		}
		var votes int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE payment_id = $1`, p.ID).Scan(&votes); err != nil {
			return err
		}
		if votes < requiredApprovals {
			return addHistory(ctx, tx, p.ID, &p.State, p.State, who.ID, fmt.Sprintf("approval %d of %d", votes, requiredApprovals))
		}
		if err := p.to(ctx, tx, Approved, who.ID, fmt.Sprintf("approval %d of %d", votes, requiredApprovals)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO outbox (payment_id) VALUES ($1)`, p.ID)
		return err
	})
}

// SetPaused updates the pilot and records the reason. The evidence is optional.
func SetPaused(ctx context.Context, tx pgx.Tx, actor string, paused bool, reason string, evidence any) error {
	if _, err := tx.Exec(ctx, `UPDATE pilot_control SET paused = $1`, paused); err != nil {
		return err
	}
	var ev []byte
	if evidence != nil {
		var err error
		if ev, err = json.Marshal(evidence); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO control_log (actor, paused, reason, evidence) VALUES ($1,$2,$3,$4)`, actor, paused, reason, ev)
	return err
}

// payment is a row held with FOR UPDATE for the life of the transaction.
// Lock order everywhere: pilot_control, then payments, then outbox.
type payment struct {
	ID, Institution, Customer, Payee, Currency, CreatedBy, State string
	AmountMinor                                                  int64
}

func lock(ctx context.Context, tx pgx.Tx, id string) (*payment, error) {
	if !uuidRE.MatchString(id) {
		return nil, errNotFound
	}
	p := &payment{ID: id}
	err := tx.QueryRow(ctx, `SELECT institution, customer, payee, currency, created_by, state, amount_minor
		FROM payments WHERE id = $1 FOR UPDATE`, id).
		Scan(&p.Institution, &p.Customer, &p.Payee, &p.Currency, &p.CreatedBy, &p.State, &p.AmountMinor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	return p, err
}

func (p *payment) in(states ...string) bool {
	for _, s := range states {
		if p.State == s {
			return true
		}
	}
	return false
}

func (p *payment) to(ctx context.Context, tx pgx.Tx, state, actor, detail string) error {
	if _, err := tx.Exec(ctx, `UPDATE payments SET state = $2 WHERE id = $1`, p.ID, state); err != nil {
		return err
	}
	from := p.State
	p.State = state
	return addHistory(ctx, tx, p.ID, &from, state, actor, detail)
}

func addHistory(ctx context.Context, tx pgx.Tx, id string, from *string, to, actor, detail string) error {
	_, err := tx.Exec(ctx, `INSERT INTO payment_history (payment_id, from_state, to_state, actor, detail)
		VALUES ($1,$2,$3,$4,$5)`, id, from, to, actor, detail)
	return err
}

type History struct {
	At     time.Time `json:"at"`
	From   *string   `json:"from"`
	To     string    `json:"to"`
	Actor  string    `json:"actor"`
	Detail string    `json:"detail"`
}

type View struct {
	ID string `json:"id"`
	Request
	CreatedBy string `json:"created_by"`
	State     string `json:"state"`
	// Track provider acceptance, cash posting and reconciliation separately.
	ProviderAccepted bool      `json:"provider_accepted"`
	CashPosted       bool      `json:"cash_posted"`
	Reconciliation   string    `json:"reconciliation"`
	Approvers        []string  `json:"approvers"`
	Unresolved       []string  `json:"unresolved"`
	History          []History `json:"history"`
}

// Get only returns payments from the caller's institution.
func (s *Store) Get(ctx context.Context, who Identity, id string) (View, error) {
	v := View{Unresolved: []string{}}
	if !uuidRE.MatchString(id) {
		return v, errNotFound
	}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.DB, opts, func(tx pgx.Tx) error {
		var paused bool
		var exceptions []string
		err := tx.QueryRow(ctx, `
			SELECT p.id::text, p.institution, customer, payee, p.currency, p.amount_minor, created_by, p.state,
			       EXISTS (SELECT FROM payment_history h WHERE h.payment_id = p.id AND to_state IN ('accepted','settled')),
			       r.entries > 0, r.status, (SELECT paused FROM pilot_control),
			       ARRAY(SELECT reviewer FROM approvals a WHERE a.payment_id = p.id ORDER BY at, reviewer),
			       ARRAY(SELECT kind FROM exceptions x WHERE x.payment_id = p.id AND resolved_at IS NULL ORDER BY id)
			FROM payments p JOIN reconciliation r ON r.payment_id = p.id
			WHERE p.id = $1 AND p.institution = $2`, id, who.Institution).
			Scan(&v.ID, &v.Institution, &v.Customer, &v.Payee, &v.Currency, &v.AmountMinor, &v.CreatedBy, &v.State,
				&v.ProviderAccepted, &v.CashPosted, &v.Reconciliation, &paused, &v.Approvers, &exceptions)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		switch v.State {
		case PendingApproval:
			v.Unresolved = append(v.Unresolved, fmt.Sprintf("waiting for %d more approval(s)", requiredApprovals-len(v.Approvers)))
		case Approved:
			if paused {
				v.Unresolved = append(v.Unresolved, "pilot paused: not submitted to the provider")
			} else {
				v.Unresolved = append(v.Unresolved, "queued for the provider")
			}
		case Submitting, Unknown:
			v.Unresolved = append(v.Unresolved, "provider outcome not known yet")
		case Accepted:
			v.Unresolved = append(v.Unresolved, "accepted by the provider, not settled")
		}
		for _, kind := range exceptions {
			v.Unresolved = append(v.Unresolved, "open exception: "+kind)
		}
		rows, err := tx.Query(ctx, `SELECT at, from_state, to_state, actor, detail
			FROM payment_history WHERE payment_id = $1 ORDER BY id`, id)
		if err != nil {
			return err
		}
		v.History, err = pgx.CollectRows(rows, pgx.RowToStructByPos[History])
		return err
	})
	return v, err
}
