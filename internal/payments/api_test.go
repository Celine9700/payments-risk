package payments_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"stablecoin-pilot/fixtures"
	"stablecoin-pilot/internal/payments"
	"stablecoin-pilot/internal/pgtest"
	"stablecoin-pilot/internal/risk"
)

func TestP6_01_FrozenExamples(t *testing.T) {
	e := newEnv(t)
	type example struct {
		Name, Body, Code string
		Status           int
	}
	var ex struct{ Payments, Events []example }
	raw, err := fixtures.FS.ReadFile("api-examples.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	created := int64(0)
	for i, x := range ex.Payments {
		r := e.create(fmt.Sprintf("example-%d", i), x.Body)
		if r.status != x.Status || r.code != x.Code {
			t.Errorf("payment %q: %d %q, want %d %q", x.Name, r.status, r.code, x.Status, x.Code)
		}
		if x.Status == 201 {
			created++
			if r.payment.State != payments.PendingApproval || r.payment.ID == "" || r.payment.CreatedBy != "C7" {
				t.Errorf("payment %q: %+v", x.Name, r.payment)
			}
		}
	}
	e.wantCount(created, `SELECT count(*) FROM payments`)
	for _, x := range ex.Events {
		r := e.call("POST", "/v1/provider/events", "", x.Body, payments.SignatureHeader, payments.Sign(secret, []byte(x.Body)))
		if r.status != x.Status || r.code != x.Code {
			t.Errorf("event %q: %d %q, want %d %q", x.Name, r.status, r.code, x.Status, x.Code)
		}
	}
	e.wantCount(1, `SELECT count(*) FROM exceptions WHERE kind = 'unmatched_event'`)
}

func TestP6_01_IdentityComesFromTheSession(t *testing.T) {
	e := newEnv(t)
	for _, who := range []string{"", "nobody"} {
		if r := e.call("POST", "/v1/payments", who, valid, "Idempotency-Key", "k"); r.status != 401 {
			t.Errorf("session %q: %d", who, r.status)
		}
	}
	if r := e.call("POST", "/v1/payments", "A", valid, "Idempotency-Key", "k"); r.status != 403 {
		t.Errorf("a reviewer created a payment: %d", r.status)
	}
	if r := e.call("POST", "/v1/payments", "C7", valid); r.code != "invalid_key" {
		t.Errorf("missing key: %+v", r)
	}
	if r := e.create("big", `{"institution":"`+strings.Repeat("x", 20<<10)+`"}`); r.status != 400 {
		t.Errorf("oversized body: %d", r.status)
	}
	id := e.create("k", valid).payment.ID
	if r := e.call("GET", "/v1/payments/"+id, "C9", ""); r.status != 404 {
		t.Errorf("another bank can see the payment: %d", r.status)
	}
	if r := e.approve(id, "C9"); r.status != 404 {
		t.Errorf("another bank can approve the payment: %d", r.status)
	}
	body := `{"event_id":"x","provider_key":"y","type":"settled","currency":"CAD","amount_minor":1}`
	if r := e.call("POST", "/v1/provider/events", "", body, payments.SignatureHeader, payments.Sign([]byte("wrong"), []byte(body))); r.status != 401 {
		t.Errorf("forged event: %d", r.status)
	}
	owner := pgtest.Conn(t, e.db, "postgres")
	if _, err := owner.Exec(ctx, `UPDATE sessions SET expires_at = now() WHERE identity = 'C7'`); err != nil {
		t.Fatal(err)
	}
	if r := e.create("k2", valid); r.status != 401 {
		t.Errorf("expired session: %d", r.status)
	}
}

func TestP6_02_IdempotentCreate(t *testing.T) {
	e := newEnv(t)
	first := e.create("key", valid)
	if first.status != 201 {
		t.Fatalf("create: %+v", first)
	}
	same := e.create("key", `{"amount_minor":12500, "currency":" cad ", "payee":"M2 ", "customer":"C7", "institution":"bank-a"}`)
	if same.status != 200 || same.payment.ID != first.payment.ID {
		t.Errorf("a retry with the same normalized fields: %d %s", same.status, same.payment.ID)
	}
	for _, changed := range []string{
		strings.Replace(valid, "12500", "12501", 1), strings.Replace(valid, "M2", "M3", 1), strings.Replace(valid, "C7", "C8", 1),
	} {
		if r := e.create("key", changed); r.status != 409 || r.code != "idempotency_conflict" {
			t.Errorf("changed payload %s: %d %s", changed, r.status, r.code)
		}
	}
	other := e.call("POST", "/v1/payments", "C9", strings.Replace(valid, "bank-a", "bank-b", 1), "Idempotency-Key", "key")
	if other.status != 201 || other.payment.ID == first.payment.ID {
		t.Errorf("the key must be scoped to the institution: %+v", other)
	}
	e.wantCount(2, `SELECT count(*) FROM payments`)
}

func TestP6_02_ConcurrentDuplicateSubmissions(t *testing.T) {
	e := newEnv(t)
	for round := range 5 {
		var wg sync.WaitGroup
		replies := make([]reply, 24)
		for i := range replies {
			body := valid
			if i%4 == 3 { // every fourth request changes the amount
				body = strings.Replace(valid, "12500", "999", 1)
			}
			wg.Go(func() { replies[i] = e.create(fmt.Sprintf("race-%d", round), body) })
		}
		wg.Wait()
		ids, statuses := map[string]bool{}, map[int]int{}
		for _, r := range replies {
			statuses[r.status]++
			if r.status < 300 {
				ids[r.payment.ID] = true
			}
		}
		if statuses[201] != 1 || len(ids) != 1 || statuses[201]+statuses[200]+statuses[409] != len(replies) || statuses[409] == 0 {
			t.Fatalf("round %d: statuses %v, ids %v", round, statuses, ids)
		}
	}
	e.wantCount(5, `SELECT count(*) FROM payments`)
}

func TestP6_02_DistinctApprovals(t *testing.T) {
	e := newEnv(t)
	ref, err := risk.LoadReference()
	if err != nil {
		t.Fatal(err)
	}
	id := e.create("k", valid).payment.ID
	if r := e.approve(id, ref.Payment.Creator); r.status != 403 || r.code != "creator_cannot_approve" {
		t.Errorf("creator approval: %d %s", r.status, r.code)
	}
	if r := e.call("POST", "/v1/payments/"+id+"/approvals", "A", `{"reviewer":"B"}`); r.status != 400 {
		t.Errorf("identity in the body: %d", r.status)
	}
	if r := e.approve(id, "OPS"); r.status != 403 {
		t.Errorf("non-reviewer: %d", r.status)
	}
	var statuses []int
	for _, who := range ref.Payment.Approvers { // A, A, B
		statuses = append(statuses, e.approve(id, who).status)
	}
	if !slices.Equal(statuses, []int{200, 409, 200}) {
		t.Errorf("fixture votes: %v", statuses)
	}
	v := e.get(id)
	if v.State != payments.Approved || len(v.Approvers) != ref.Payment.Authorizations {
		t.Errorf("after the votes: %+v", v)
	}
	if r := e.approve(id, "D"); r.code != "not_pending" {
		t.Errorf("late vote: %+v", r)
	}
	// Try invalid votes and edits directly in SQL to check the database rules.
	id2 := e.create("k2", valid).payment.ID
	e.approve(id2, "A")
	for name, sql := range map[string]string{
		"creator vote":       `INSERT INTO approvals (payment_id, creator, reviewer) VALUES ($1, 'C7', 'C7')`,
		"forged creator":     `INSERT INTO approvals (payment_id, creator, reviewer) VALUES ($1, 'D', 'C7')`,
		"second vote":        `INSERT INTO approvals (payment_id, creator, reviewer) VALUES ($1, 'C7', 'A')`,
		"changed amount":     `UPDATE payments SET amount_minor = 1 WHERE id = $1`,
		"deleted payment":    `DELETE FROM payments WHERE id = $1`,
		"removed vote":       `DELETE FROM approvals WHERE payment_id = $1`,
		"overwritten events": `UPDATE payment_history SET detail = '' WHERE payment_id = $1`,
	} {
		if _, err := e.store.DB.Exec(ctx, sql, id2); err == nil {
			t.Errorf("the database accepted: %s", name)
		}
	}
}

func TestP6_02_ConcurrentApprovals(t *testing.T) {
	e := newEnv(t)
	for round := range 8 {
		id := e.create(fmt.Sprintf("k%d", round), valid).payment.ID
		var wg sync.WaitGroup
		voters := []string{"A", "A", "A", "B", "B", "D", "D", "C7"}
		if round%2 == 1 {
			voters = []string{"A", "A", "A", "A", "A", "A"} // six votes from A still count as one
		}
		var mu sync.Mutex
		accepted := map[string]int{}
		for _, who := range voters {
			wg.Go(func() {
				if e.approve(id, who).status == 200 {
					mu.Lock()
					accepted[who]++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		want, state, outbox := 2, payments.Approved, int64(1)
		if round%2 == 1 {
			want, state, outbox = 1, payments.PendingApproval, 0
		}
		if len(accepted) != want || accepted["C7"] > 0 {
			t.Errorf("round %d accepted votes %v", round, accepted)
		}
		for who, n := range accepted {
			if n != 1 {
				t.Errorf("%s voted %d times", who, n)
			}
		}
		e.wantState(id, state)
		e.wantCount(outbox, `SELECT count(*) FROM outbox WHERE payment_id = $1`, id)
	}
}
