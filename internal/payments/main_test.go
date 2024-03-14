package payments_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"stablecoin-pilot/internal/dispatch"
	"stablecoin-pilot/internal/payments"
	"stablecoin-pilot/internal/pgtest"
	"stablecoin-pilot/internal/provider"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

var (
	ctx    = context.Background()
	secret = []byte("test-only-secret-test-only-secret")
)

const valid = `{"institution":"bank-a","customer":"C7","payee":"M2","currency":"CAD","amount_minor":12500}`

type env struct {
	*testing.T
	db    string
	store *payments.Store
	api   *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Parallel()
	name := pgtest.New(t)
	e := &env{T: t, db: name, store: &payments.Store{DB: pgtest.Pool(t, name, "pilot_app")}}
	owner := pgtest.Conn(t, name, "postgres")
	for _, id := range []string{"C7", "A", "B", "D", "OPS", "C9"} {
		hash := sha256.Sum256([]byte(id))
		if _, err := owner.Exec(ctx, `INSERT INTO sessions VALUES ($1, $2, now() + interval '1 hour')`, hash[:], id); err != nil {
			t.Fatal(err)
		}
	}
	e.api = httptest.NewServer(e.store.Handler("mock-provider", secret))
	t.Cleanup(e.api.Close)
	return e
}

type reply struct {
	status  int
	payment payments.View
	code    string
	outcome string
}

// call sends a test request using the caller's name as the session token.
func (e *env) call(method, path, who, body string, headers ...string) reply {
	e.Helper()
	req, err := http.NewRequest(method, e.api.URL+path, bytes.NewReader([]byte(body)))
	if err != nil {
		e.Fatal(err)
	}
	if who != "" {
		req.Header.Set("Authorization", "Bearer "+who)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.Error(err) // Fatal must run in the test goroutine
		return reply{}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.Error(err)
	}
	r := reply{status: resp.StatusCode}
	var other struct {
		Error   struct{ Code string }
		Outcome string
	}
	if json.Unmarshal(raw, &other) != nil || json.Unmarshal(raw, &r.payment) != nil {
		e.Errorf("%s %s: unreadable reply %s", method, path, raw)
	}
	r.code, r.outcome = other.Error.Code, other.Outcome
	return r
}

func (e *env) create(key, body string) reply {
	e.Helper()
	return e.call("POST", "/v1/payments", "C7", body, "Idempotency-Key", key)
}

func (e *env) approve(id, who string) reply {
	e.Helper()
	return e.call("POST", "/v1/payments/"+id+"/approvals", who, "")
}

// approved returns a payment that is queued for the provider.
func (e *env) approved(key string) string {
	e.Helper()
	id := e.create(key, valid).payment.ID
	e.approve(id, "A")
	if r := e.approve(id, "B"); r.status != 200 || r.payment.State != payments.Approved {
		e.Fatalf("approval failed: %+v", r)
	}
	return id
}

func (e *env) get(id string) payments.View {
	e.Helper()
	return e.call("GET", "/v1/payments/"+id, "C7", "").payment
}

func (e *env) wantState(id, state string) {
	e.Helper()
	if got := e.get(id); got.State != state {
		e.Fatalf("state %s, want %s; history %+v", got.State, state, got.History)
	}
}

func (e *env) count(sql string, args ...any) (n int64) {
	e.Helper()
	if err := e.store.DB.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		e.Fatal(err)
	}
	return n
}

func (e *env) wantCount(want int64, sql string, args ...any) {
	e.Helper()
	if got := e.count(sql, args...); got != want {
		e.Fatalf("got %d, want %d: %s", got, want, sql)
	}
}

// balance is the payee's credits less debits.
func (e *env) balance(id string) int64 {
	e.Helper()
	return e.count(`SELECT payee_net_minor::bigint FROM reconciliation WHERE payment_id = $1`, id)
}

func (e *env) event(eventID, key, kind string, amount int64) string {
	e.Helper()
	body := fmt.Sprintf(`{"event_id":%q,"provider_key":%q,"type":%q,"currency":"CAD","amount_minor":%d}`, eventID, key, kind, amount)
	r := e.call("POST", "/v1/provider/events", "", body, payments.SignatureHeader, payments.Sign(secret, []byte(body)))
	if r.status != 200 {
		e.Errorf("event %s: HTTP %d %s", eventID, r.status, r.code)
	}
	return r.outcome
}

// fake is a scripted provider.
type fake struct {
	submit, status func(key string) payments.Result
	keys           []string
}

func (f *fake) Submit(_ context.Context, j payments.Job) payments.Result {
	f.keys = append(f.keys, j.ProviderKey)
	return f.submit(j.ProviderKey)
}

func (f *fake) Status(_ context.Context, key string) payments.Result { return f.status(key) }

func says(kind string) func(string) payments.Result {
	return func(string) payments.Result {
		return payments.Result{Kind: kind, Currency: "CAD", AmountMinor: 12500, Detail: "scripted " + kind}
	}
}

func (e *env) worker(p dispatch.Provider) *dispatch.Worker {
	return &dispatch.Worker{Store: e.store, Provider: p, Timeout: 200 * time.Millisecond, Lease: time.Second, Retry: time.Millisecond}
}

// step waits for the next due job and runs it.
func (e *env) step(w *dispatch.Worker) {
	e.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		worked, err := w.Step(ctx)
		if err != nil {
			e.Fatal(err)
		}
		if worked {
			return
		}
	}
	e.Fatal("no job became due")
}

func (e *env) idle(w *dispatch.Worker) {
	e.Helper()
	time.Sleep(20 * time.Millisecond)
	if worked, err := w.Step(ctx); worked || err != nil {
		e.Fatalf("worker should have nothing to do: worked %v, err %v", worked, err)
	}
}

func mockProvider(e *env, m *provider.Mock) (*httptest.Server, provider.Client) {
	m.EventURL, m.Secret = e.api.URL+"/v1/provider/events", secret
	s := httptest.NewServer(m.Handler())
	e.Cleanup(s.Close)
	return s, provider.Client{BaseURL: s.URL}
}
