package payments_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"stablecoin-pilot/internal/payments"
	"stablecoin-pilot/internal/pgtest"
	"stablecoin-pilot/internal/provider"
	"stablecoin-pilot/internal/risk"
)

// Check the payee's balance after each step in the fixture, including the timeout.
func TestP6_03_FixtureTrace(t *testing.T) {
	e := newEnv(t)
	ref, err := risk.LoadReference()
	if err != nil {
		t.Fatal(err)
	}
	id := e.approved("k")
	f := &fake{submit: says(payments.ResultUnknown), status: says(payments.ResultUnknown)}
	w := e.worker(f)
	e.step(w) // the submission itself times out
	var trace []int64
	for i, kind := range ref.Payment.ProviderEvents {
		if kind == "timeout" {
			e.step(w)
		} else if got := e.event("evt-"+kind, id, kind, ref.Payment.AmountMinor); (got == payments.EventDuplicate) != (i > 0 && ref.Payment.ProviderEvents[i-1] == kind) {
			t.Errorf("event %d %s: %s", i, kind, got)
		}
		trace = append(trace, e.balance(id))
	}
	if !slices.Equal(trace, ref.Payment.BalanceEffects) {
		t.Errorf("balances %v, want %v", trace, ref.Payment.BalanceEffects)
	}
	e.wantCount(int64(ref.Payment.Postings), `SELECT count(*) FROM journal_entries WHERE payment_id = $1`, id)
	e.wantCount(4, `SELECT count(*) FROM journal_lines`)
	e.wantCount(1, `SELECT count(*) FROM journal_entries r JOIN journal_entries s ON s.id = r.reverses WHERE r.effect = 'return' AND s.effect = 'settlement'`)
	v := e.get(id)
	if v.State != payments.Returned || v.Reconciliation != "matched" || len(v.Unresolved) != 0 {
		t.Errorf("final view: %+v", v)
	}
	if len(f.keys) != 1 {
		t.Errorf("submitted %d times", len(f.keys))
	}
}

func TestP6_03_TimeoutQueriesBeforeResubmitting(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	f := &fake{submit: says(payments.ResultUnknown), status: says(payments.ResultUnknown)}
	w := e.worker(f)
	e.step(w)
	e.wantState(id, payments.Unknown)
	e.step(w)
	e.step(w)
	if len(f.keys) != 1 {
		t.Fatalf("resubmitted while the outcome was unknown: %v", f.keys)
	}
	f.status = says(payments.ResultNotFound)
	e.step(w)
	f.submit = says(payments.Accepted)
	e.step(w)
	e.wantState(id, payments.Accepted)
	if !slices.Equal(f.keys, []string{id, id}) {
		t.Errorf("provider keys %v, want the payment id twice", f.keys)
	}
	if v := e.get(id); !v.ProviderAccepted || v.CashPosted {
		t.Errorf("acceptance is not a cash posting: %+v", v)
	}
	// The lookup catches the missing settlement. The late event must leave the balance alone.
	f.status = says(payments.Settled)
	e.step(w)
	e.wantState(id, payments.Settled)
	if v := e.get(id); v.Reconciliation != "break" {
		t.Errorf("no provider event backs this posting yet, got %s", v.Reconciliation)
	}
	e.event("late", id, "settled", 12500)
	if v := e.get(id); v.Reconciliation != "matched" {
		t.Errorf("after the late event: %s", v.Reconciliation)
	}
	e.wantCount(2, `SELECT count(*) FROM journal_lines`)
	e.idle(w)
}

// Use the real client against a mock that accepts before the timeout but replies after it.
func TestP6_03_SlowProviderIsNotPaidTwice(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	s, client := mockProvider(e, &provider.Mock{Delay: time.Second, Duplicates: 2})
	w := e.worker(client)
	e.step(w)
	e.wantState(id, payments.Unknown)
	e.step(w)
	e.wantState(id, payments.Accepted)
	resp, err := http.Get(s.URL + "/payments/" + id)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if n := resp.Header.Get("X-Mock-Submissions"); n != "1" {
		t.Errorf("provider saw %s submissions", n)
	}
	for _, status := range []string{"settled", "returned"} {
		resp, err := http.Post(s.URL+"/simulate/"+id+"/"+status, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("simulate %s: %d", status, resp.StatusCode)
		}
	}
	e.wantState(id, payments.Returned)
	e.wantCount(4, `SELECT count(*) FROM journal_lines`)
}

func TestP6_03_NoLookupNeedsManualReview(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	_, client := mockProvider(e, &provider.Mock{Delay: time.Second, NoLookup: true})
	w := e.worker(client)
	e.step(w)
	e.step(w)
	e.wantState(id, payments.ManualReview)
	if v := e.get(id); !slices.Contains(v.Unresolved, "open exception: manual_review") {
		t.Errorf("unresolved reasons: %v", v.Unresolved)
	}
	e.idle(w)
	e.event("evt", id, "settled", 12500) // the provider's event settles the question
	if v := e.get(id); v.State != payments.Settled || len(v.Unresolved) != 0 {
		t.Errorf("after settlement: %+v", v)
	}
}

func TestP6_03_ClientTreatsUnclearAnswersAsUnknown(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status int
		body   string
		submit string
		lookup string
	}{
		{200, `{"status":"accepted","currency":"CAD","amount_minor":5}`, "accepted", "accepted"},
		{200, `{"status":"rejected","currency":"CAD","amount_minor":5}`, "rejected", "rejected"},
		{200, `<html>`, "unknown", "unknown"},
		{200, `{"status":"fine"}`, "unknown", "unknown"},
		{500, `{"status":"accepted"}`, "unknown", "unknown"},
		{404, `{}`, "unknown", "unknown"}, // a bad URL can also return 404
		{404, `{"status":"not_found"}`, "unknown", "not_found"},
		{501, `{"status":"unsupported"}`, "unknown", "no_lookup"},
		{302, `{"status":"accepted"}`, "unknown", "unknown"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		client := provider.Client{BaseURL: s.URL}
		if got := client.Submit(ctx, payments.Job{}).Kind; got != c.submit {
			t.Errorf("submit %d %s: %s, want %s", c.status, c.body, got, c.submit)
		}
		if got := client.Status(ctx, "k").Kind; got != c.lookup {
			t.Errorf("lookup %d %s: %s, want %s", c.status, c.body, got, c.lookup)
		}
		s.Close()
	}
}

func TestP6_03_ContradictionsOpenExceptions(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	if got := e.event("early", id, "settled", 12500); got != payments.EventException || e.balance(id) != 0 {
		t.Errorf("settlement of an unsent payment: %s, balance %d", got, e.balance(id))
	}
	e.step(e.worker(&fake{submit: says(payments.Accepted)}))
	if got := e.event("wrong", id, "settled", 12501); got != payments.EventException || e.balance(id) != 0 {
		t.Errorf("wrong amount: %s, balance %d", got, e.balance(id))
	}
	if got := e.event("s1", id, "settled", 12500); got != payments.EventApplied {
		t.Errorf("settlement: %s", got)
	}
	for range 2 {
		if got := e.event("s1", id, "settled", 99999); got != payments.EventException {
			t.Errorf("contradictory duplicate: %s", got)
		}
	}
	if got := e.event("s2", id, "settled", 12500); got != payments.EventApplied || e.balance(id) != 12500 {
		t.Errorf("second settlement event: %s, balance %d", got, e.balance(id))
	}
	if got := e.event("r1", id, "rejected", 12500); got != payments.EventException {
		t.Errorf("rejection after settlement: %s", got)
	}
	e.wantCount(1, `SELECT count(*) FROM exceptions WHERE kind = 'contradictory_event' AND detail #>> '{received,amount_minor}' = '99999' AND detail #>> '{first,amount_minor}' = '12500'`)
	e.wantCount(4, `SELECT count(*) FROM exceptions WHERE payment_id = $1`, id)
	e.wantCount(2, `SELECT count(*) FROM journal_lines`)
	e.wantState(id, payments.Settled)
	if v := e.get(id); v.Reconciliation != "exception" {
		t.Errorf("reconciliation %s", v.Reconciliation)
	}
}

func TestP6_03_LookupWithAnotherAmountIsNotTrusted(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	e.step(e.worker(&fake{submit: func(string) payments.Result {
		return payments.Result{Kind: payments.Settled, Currency: "CAD", AmountMinor: 1}
	}}))
	e.wantState(id, payments.ManualReview)
	e.wantCount(0, `SELECT count(*) FROM journal_entries`)
}

func TestP6_03_ReturnBeforeSettlement(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	e.step(e.worker(&fake{submit: says(payments.Accepted)}))
	if got := e.event("ret", id, "returned", 12500); got != payments.EventException || e.balance(id) != 0 {
		t.Errorf("early return: %s", got)
	}
	e.event("set", id, "settled", 12500)
	v := e.get(id)
	if v.State != payments.Returned || e.balance(id) != 0 || v.Reconciliation != "matched" || len(v.Unresolved) != 0 {
		t.Errorf("after the late settlement: %+v", v)
	}
	e.wantCount(4, `SELECT count(*) FROM journal_lines`)
}

func TestP6_03_ConcurrentEventsPostOnce(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	e.step(e.worker(&fake{submit: says(payments.Accepted)}))
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() { e.event([]string{"a", "b", "c"}[i%3], id, "settled", 12500) })
	}
	wg.Wait()
	e.wantCount(1, `SELECT count(*) FROM journal_entries`)
	e.wantCount(2, `SELECT count(*) FROM journal_lines`)
	e.wantCount(0, `SELECT count(*) FROM exceptions`)
	if b := e.balance(id); b != 12500 {
		t.Errorf("balance %d", b)
	}
}

func TestP6_03_JournalRejectsUnbalancedAndModifiedRows(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	owner := pgtest.Conn(t, e.db, "postgres") // even the database owner has to balance the books
	entry := `WITH e AS (INSERT INTO journal_entries (payment_id, effect, source) VALUES ('` + id + `', 'settlement', 'test') RETURNING id)
		INSERT INTO journal_lines (entry_id, side, account, currency, amount_minor) SELECT id, side, 'x', cur, amount FROM e, (VALUES `
	for name, sql := range map[string]string{
		"no lines":       `INSERT INTO journal_entries (payment_id, effect, source) VALUES ('` + id + `', 'settlement', 'test')`,
		"one line":       entry + `('debit','CAD',12500)) v(side,cur,amount)`,
		"unequal":        entry + `('debit','CAD',12500),('credit','CAD',12499)) v(side,cur,amount)`,
		"wrong amount":   entry + `('debit','CAD',5),('credit','CAD',5)) v(side,cur,amount)`,
		"mixed currency": entry + `('debit','CAD',12500),('credit','USD',12500)) v(side,cur,amount)`,
	} {
		if _, err := owner.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "not balanced") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := owner.Exec(ctx, entry+`('debit','CAD',12500),('credit','CAD',12500)) v(side,cur,amount)`); err != nil {
		t.Fatalf("a balanced entry was refused: %v", err)
	}
	for _, sql := range []string{
		`UPDATE journal_lines SET amount_minor = 1`, `DELETE FROM journal_lines`, `UPDATE journal_entries SET source = 'x'`,
		`DELETE FROM journal_entries`, `TRUNCATE journal_lines`, `UPDATE provider_events SET amount_minor = 1`,
	} {
		if _, err := owner.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if _, err := owner.Exec(ctx, `INSERT INTO journal_entries (payment_id, effect, source) VALUES ('`+id+`', 'settlement', 'again')`); err == nil {
		t.Error("a second settlement entry was accepted")
	}
}

func TestP6_03_LostLeaseDropsTheResult(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	slow, err := e.store.Claim(ctx, time.Millisecond)
	if err != nil || slow == nil || !slow.Submit {
		t.Fatalf("claim: %+v %v", slow, err)
	}
	time.Sleep(10 * time.Millisecond)
	next, err := e.store.Claim(ctx, time.Minute)
	if err != nil || next == nil || next.Submit {
		t.Fatalf("the second worker must query, not submit: %+v %v", next, err)
	}
	if none, err := e.store.Claim(ctx, time.Minute); none != nil || err != nil {
		t.Errorf("a leased job was handed out again: %+v %v", none, err)
	}
	if err := e.store.Record(ctx, *slow, says(payments.Rejected)(""), time.Millisecond); !errors.Is(err, payments.ErrLeaseLost) {
		t.Errorf("stale result: %v", err)
	}
	if err := e.store.Record(ctx, *next, says(payments.Accepted)(""), time.Millisecond); err != nil {
		t.Error(err)
	}
	e.wantState(id, payments.Accepted)
}

func TestP6_03_PauseBlocksOnlyNewSubmissions(t *testing.T) {
	e := newEnv(t)
	sent, queued := e.approved("sent"), e.approved("queued")
	f := &fake{submit: says(payments.Accepted), status: says(payments.Accepted)}
	w := e.worker(f)
	e.step(w) // the oldest job
	e.wantState(sent, payments.Accepted)
	pause := func(who, on string) int {
		return e.call("PUT", "/v1/pilot/pause", who, `{"paused":`+on+`,"reason":"drill"}`).status
	}
	if pause("A", "true") != 403 || pause("OPS", "true") != 200 {
		t.Fatal("only the operator may pause")
	}
	if r := e.create("new", valid); r.status != 423 || r.code != "pilot_paused" {
		t.Errorf("new submission while paused: %d %s", r.status, r.code)
	}
	if r := e.create("sent", valid); r.status != 200 || r.payment.ID != sent {
		t.Errorf("a retry while paused must return the original: %d", r.status)
	}
	e.step(w) // a status check
	e.step(w)
	if !slices.Equal(f.keys, []string{sent}) {
		t.Errorf("submitted while paused: %v", f.keys)
	}
	e.event("s", sent, "settled", 12500)
	e.event("r", sent, "returned", 12500)
	e.wantState(sent, payments.Returned)
	e.idle(w)
	e.wantState(queued, payments.Approved)
	if pause("OPS", "false") != 200 {
		t.Fatal("resume failed")
	}
	e.step(w)
	e.wantState(queued, payments.Accepted)
}

// If a lookup finds no payment during a pause, wait for the pilot to resume before retrying.
func TestP6_03_PauseHoldsResends(t *testing.T) {
	e := newEnv(t)
	id := e.approved("k")
	f := &fake{submit: says(payments.ResultUnknown), status: says(payments.ResultNotFound)}
	w := e.worker(f)
	e.step(w)
	e.call("PUT", "/v1/pilot/pause", "OPS", `{"paused":true,"reason":"drill"}`)
	e.step(w)
	e.wantState(id, payments.Approved)
	e.idle(w)
	if len(f.keys) != 1 {
		t.Errorf("resent while paused: %v", f.keys)
	}
}

type countingProvider struct{ submits atomic.Int64 }

func (c *countingProvider) Submit(context.Context, payments.Job) payments.Result {
	c.submits.Add(1)
	return says(payments.Accepted)("")
}
func (c *countingProvider) Status(context.Context, string) payments.Result {
	return says(payments.Accepted)("")
}

func TestP6_03_ManyWorkersAndEvents(t *testing.T) {
	e := newEnv(t)
	var ids []string
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		ids = append(ids, e.approved(k))
	}
	p := &countingProvider{}
	run, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	var wg sync.WaitGroup
	for range 4 {
		w := e.worker(p)
		w.Lease = 10 * time.Second
		wg.Go(func() {
			if err := w.Run(run); err != nil {
				t.Error(err)
			}
		})
	}
	for _, id := range ids {
		wg.Go(func() {
			for run.Err() == nil && e.get(id).State != payments.Accepted {
				time.Sleep(5 * time.Millisecond)
			}
			for range 3 {
				e.event("s-"+id, id, "settled", 12500)
			}
		})
	}
	wg.Wait()
	if n := p.submits.Load(); n != int64(len(ids)) {
		t.Errorf("%d submissions for %d payments", n, len(ids))
	}
	e.wantCount(int64(len(ids)), `SELECT count(*) FROM reconciliation WHERE status = 'matched' AND state = 'settled'`)
	e.wantCount(int64(2*len(ids)), `SELECT count(*) FROM journal_lines`)
}
