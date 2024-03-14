// Package dashboard renders read-only pages. Its database role can only SELECT.
package dashboard

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stablecoin-pilot/internal/money"
	"stablecoin-pilot/internal/risk"
)

//go:embed page.html
var pageHTML string

//go:embed style.css
var static embed.FS

var page = template.Must(template.New("page").Funcs(template.FuncMap{
	"money": money.Format,
	"tone":  tone,
}).Parse(pageHTML))

type Server struct {
	DB  *pgxpool.Pool
	Now func() time.Time
}

// tone shows the green badge only when Decision.Green passes.
func tone(d risk.Decision) string {
	switch {
	case d.Green():
		return "good"
	case d.Action == risk.Pause:
		return "critical"
	default:
		return "warning"
	}
}

type cell struct{ Text, Href string }

type table struct {
	Title string
	Cols  []string
	Rows  [][]cell
}

type control struct {
	Paused            bool
	At, Actor, Reason string
}

type view struct {
	Title    string
	Now      string
	Control  *control
	Decision *risk.Decision
	Tables   []table
	Replays  []replay
	Study    *risk.Study
	Panels   []panel
}

type replay struct {
	Name     string
	Decision risk.Decision
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page(s.overview))
	mux.HandleFunc("GET /risk", s.page(s.risk))
	mux.HandleFunc("GET /payments/{id}", s.page(s.payment))
	mux.HandleFunc("GET /exceptions/{id}", s.page(s.exception))
	mux.Handle("GET /style.css", http.FileServerFS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// There is no sign-in. Allow only loopback hosts until we have sessions.
		if !loopback(r.Host) {
			http.Error(w, "loopback only", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func loopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

var errNoRecord = errors.New("no such record")

func (s *Server) page(build func(context.Context, pgx.Tx, *http.Request, *view) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := &view{Now: s.Now().UTC().Format(time.RFC3339)}
		opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
		err := pgx.BeginTxFunc(r.Context(), s.DB, opts, func(tx pgx.Tx) error { return build(r.Context(), tx, r, v) })
		var buf bytes.Buffer
		if err == nil {
			err = page.Execute(&buf, v)
		}
		switch {
		case errors.Is(err, errNoRecord):
			http.Error(w, "No such record.", http.StatusNotFound)
		case err != nil:
			slog.Error("dashboard page failed", "path", r.URL.Path, "err", err)
			http.Error(w, "The page could not be built.", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if _, err := buf.WriteTo(w); err != nil {
				slog.Warn("client went away", "err", err)
			}
		}
	}
}

// query renders any result as text. payment_id and exception_id columns become links.
func query(ctx context.Context, tx pgx.Tx, title, sql string, args ...any) (table, error) {
	t := table{Title: title}
	rows, err := tx.Query(ctx, sql, append([]any{pgx.QueryResultFormats{pgx.TextFormatCode}}, args...)...)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	for _, f := range rows.FieldDescriptions() {
		t.Cols = append(t.Cols, f.Name)
	}
	for rows.Next() {
		var row []cell
		for i, raw := range rows.RawValues() {
			c := cell{Text: string(raw)}
			if raw == nil {
				c.Text = "-"
			} else if t.Cols[i] == "payment_id" {
				c.Href = "/payments/" + c.Text
			} else if t.Cols[i] == "exception_id" {
				c.Href = "/exceptions/" + c.Text
			}
			row = append(row, c)
		}
		t.Rows = append(t.Rows, row)
	}
	return t, rows.Err()
}

func (v *view) add(ctx context.Context, tx pgx.Tx, title, sql string, args ...any) error {
	t, err := query(ctx, tx, title, sql, args...)
	v.Tables = append(v.Tables, t)
	return err
}

func (s *Server) overview(ctx context.Context, tx pgx.Tx, _ *http.Request, v *view) error {
	v.Title = "Pilot overview"
	v.Control = &control{}
	err := tx.QueryRow(ctx, `SELECT paused, COALESCE(at::text, '-'), COALESCE(actor, '-'), COALESCE(reason, 'never paused')
		FROM pilot_control LEFT JOIN (SELECT at, actor, reason FROM control_log ORDER BY id DESC LIMIT 1) l ON true`).
		Scan(&v.Control.Paused, &v.Control.At, &v.Control.Actor, &v.Control.Reason)
	if err != nil {
		return err
	}
	// Check freshness on every page load. A green badge can expire.
	policy, err := risk.LoadPolicy()
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (metric) metric, value, source, observed_at
		FROM risk_observations ORDER BY metric, observed_at DESC, id DESC`)
	if err != nil {
		return err
	}
	obs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[risk.Observation])
	if err != nil {
		return err
	}
	d := policy.Evaluate(obs, s.Now())
	v.Decision = &d
	if err := v.add(ctx, tx, "Open exceptions", `SELECT id AS exception_id, kind, payment_id, provider, event_id, opened_at
		FROM exceptions WHERE resolved_at IS NULL ORDER BY id DESC LIMIT 200`); err != nil {
		return err
	}
	if err := v.add(ctx, tx, "Reconciliation, newest 200 payments", `SELECT payment_id, state, currency, amount_minor, settled_event_minor,
		returned_event_minor, payee_net_minor, status AS reconciliation FROM reconciliation ORDER BY created_at DESC LIMIT 200`); err != nil {
		return err
	}
	return v.add(ctx, tx, "Pause log", `SELECT at, actor, paused, reason, evidence FROM control_log ORDER BY id DESC LIMIT 50`)
}

func (s *Server) risk(_ context.Context, _ pgx.Tx, _ *http.Request, v *view) error {
	v.Title = "Scenario replay"
	policy, err := risk.LoadPolicy()
	if err != nil {
		return err
	}
	scenarios, err := risk.LoadScenarios()
	if err != nil {
		return err
	}
	for _, sc := range scenarios {
		v.Replays = append(v.Replays, replay{sc.Name, policy.Evaluate(sc.At(s.Now()), s.Now())})
	}
	study, err := risk.RunStudy()
	if err != nil {
		return err
	}
	v.Study = &study
	v.Panels = panels(study)
	return nil
}

func (s *Server) payment(ctx context.Context, tx pgx.Tx, r *http.Request, v *view) error {
	v.Title = "Payment trace"
	return v.sources(ctx, tx, r.PathValue("id"))
}

func (s *Server) exception(ctx context.Context, tx pgx.Tx, r *http.Request, v *view) error {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return errNoRecord
	}
	v.Title = "Exception " + strconv.FormatInt(id, 10)
	if err := v.add(ctx, tx, "Exception", `SELECT id AS exception_id, kind, payment_id, provider, event_id, opened_at, resolved_at, jsonb_pretty(detail) AS detail
		FROM exceptions WHERE id = $1`, id); err != nil {
		return err
	}
	if len(v.Tables[0].Rows) == 0 {
		return errNoRecord
	}
	if err := v.add(ctx, tx, "Source event as first received", `SELECT e.* FROM provider_events e JOIN exceptions x USING (provider, event_id) WHERE x.id = $1`, id); err != nil {
		return err
	}
	if payment := v.Tables[0].Rows[0][2]; payment.Href != "" {
		return v.sources(ctx, tx, payment.Text)
	}
	return nil
}

// sources lists every record behind one payment.
func (v *view) sources(ctx context.Context, tx pgx.Tx, id string) error {
	first := len(v.Tables)
	for _, q := range []struct{ title, sql string }{
		{"Instruction", `SELECT id AS payment_id, institution, customer, payee, currency, amount_minor, created_by, state, idem_key, created_at FROM payments WHERE id::text = $1`},
		{"Reconciliation", `SELECT settled_event_minor, returned_event_minor, entries, payee_net_minor, open_exceptions, status FROM reconciliation WHERE payment_id::text = $1`},
		{"Approvals", `SELECT reviewer, at FROM approvals WHERE payment_id::text = $1 ORDER BY at`},
		{"History", `SELECT at, from_state, to_state, actor, detail FROM payment_history WHERE payment_id::text = $1 ORDER BY id`},
		{"Delivery", `SELECT submissions, checks, next_at, lease_until, closed_at FROM outbox WHERE payment_id::text = $1`},
		{"Provider events", `SELECT event_id, type, currency, amount_minor, received_at, raw FROM provider_events WHERE payment_id::text = $1 ORDER BY received_at`},
		{"Journal lines", `SELECT entry_id, effect, reverses, side, account, currency, amount_minor, source, posted_at
			FROM journal_entries e JOIN journal_lines l ON l.entry_id = e.id WHERE payment_id::text = $1 ORDER BY entry_id, side DESC`},
		{"Exceptions", `SELECT id AS exception_id, kind, opened_at, resolved_at FROM exceptions WHERE payment_id::text = $1 ORDER BY id`},
	} {
		if err := v.add(ctx, tx, q.title, q.sql, id); err != nil {
			return fmt.Errorf("%s: %w", q.title, err)
		}
	}
	if len(v.Tables[first].Rows) == 0 {
		return errNoRecord
	}
	return nil
}
