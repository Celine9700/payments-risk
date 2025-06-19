package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"stablecoin-pilot/internal/pgtest"
)

// Run the test binary as the pilot so the race detector stays on in child processes.
func TestMain(m *testing.M) {
	if os.Getenv("PILOT_CHILD") == "1" {
		main()
		return
	}
	pgtest.Main(m)
}

func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "PILOT_CHILD=1", "PILOT="+os.Args[0], "PILOT_WEBHOOK_SECRET="+strings.Repeat("test-only-", 4))
	return cmd
}

// spawn starts a pilot process. For servers it returns the base URL.
func spawn(t *testing.T, server bool, args ...string) (*exec.Cmd, string) {
	t.Helper()
	if server {
		args = append(args, "-addr", "127.0.0.1:0")
	}
	cmd := command(context.Background(), os.Args[0], args...)
	pipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	addr := make(chan string, 1)
	go func() {
		for sc := bufio.NewScanner(pipe); sc.Scan(); {
			if _, a, ok := strings.Cut(sc.Text(), "listening addr="); ok {
				addr <- a
			}
			if strings.Contains(sc.Text(), "DATA RACE") {
				t.Errorf("%s: data race", args[0])
			}
		}
	}()
	if !server {
		return cmd, ""
	}
	select {
	case a := <-addr:
		return cmd, "http://" + a
	case <-time.After(20 * time.Second):
		t.Fatalf("%s did not start", args[0])
		return nil, ""
	}
}

func send(t *testing.T, method, url, token, key, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestP6_03_KilledWorkerRecoversToOnePosting(t *testing.T) {
	t.Parallel()
	name := pgtest.New(t)
	app := pgtest.DSN(name, "pilot_app")
	db := pgtest.Conn(t, name, "postgres")
	token := map[string]string{}
	for _, who := range []string{"C7", "A", "B"} {
		out, err := command(context.Background(), os.Args[0], "session", "-db", pgtest.DSN(name, "postgres"), "-identity", who).Output()
		if err != nil {
			t.Fatal(err)
		}
		token[who] = strings.TrimSpace(string(out))
	}
	_, api := spawn(t, true, "api", "-db", app)
	// The provider accepts immediately but waits a minute to reply.
	// That gives us time to kill the worker before it saves the result.
	_, prov := spawn(t, true, "provider", "-events", api+"/v1/provider/events", "-delay", "1m", "-duplicates", "2")

	status, _, body := send(t, "POST", api+"/v1/payments", token["C7"], "k", `{"institution":"bank-a","customer":"C7","payee":"M2","currency":"CAD","amount_minor":12500}`)
	m := regexp.MustCompile(`"id":"([0-9a-f-]{36})"`).FindStringSubmatch(body)
	if status != 201 || m == nil {
		t.Fatalf("create: %d %s", status, body)
	}
	id := m[1]
	for _, who := range []string{"A", "B"} {
		if status, _, body := send(t, "POST", api+"/v1/payments/"+id+"/approvals", token[who], "", ""); status != 200 {
			t.Fatalf("approval by %s: %d %s", who, status, body)
		}
	}
	state := func() (s string) {
		if err := db.QueryRow(context.Background(), `SELECT state FROM payments WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	accepted := func() bool { status, _, _ := send(t, "GET", prov+"/payments/"+id, "", "", ""); return status == 200 }
	workerArgs := []string{"worker", "-db", app, "-provider", prov, "-timeout", "30s", "-lease", "31s", "-retry", "20ms"}

	first, _ := spawn(t, false, workerArgs...)
	eventually(t, "provider acceptance", accepted)
	if err := first.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	err := first.Wait()
	if ws, ok := first.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("worker did not die from SIGKILL: %v", err)
	}
	if s := state(); s != "submitting" {
		t.Fatalf("state after the crash is %s; the result was recorded before the kill", s)
	}
	// Expire the lease in SQL. No need to make the test wait out the clock.
	if _, err := db.Exec(context.Background(), `UPDATE outbox SET lease_until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	spawn(t, false, workerArgs...)
	eventually(t, "recovery", func() bool { return state() == "accepted" })
	if _, h, _ := send(t, "GET", prov+"/payments/"+id, "", "", ""); h.Get("X-Mock-Submissions") != "1" {
		t.Errorf("the provider received %s submissions, want 1", h.Get("X-Mock-Submissions"))
	}
	if status, _, body := send(t, "POST", prov+"/simulate/"+id+"/settled", "", "", ""); status != 200 {
		t.Fatalf("settlement events: %d %s", status, body)
	}
	var entries, lines, debit, credit, events, exceptions int64
	err = db.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM journal_entries), count(*),
		sum(amount_minor) FILTER (WHERE side = 'debit')::bigint, sum(amount_minor) FILTER (WHERE side = 'credit')::bigint,
		(SELECT count(*) FROM provider_events), (SELECT count(*) FROM exceptions) FROM journal_lines`).
		Scan(&entries, &lines, &debit, &credit, &events, &exceptions)
	if err != nil {
		t.Fatal(err)
	}
	if entries != 1 || lines != 2 || debit != 12500 || credit != 12500 || events != 1 || exceptions != 0 {
		t.Errorf("entries %d, lines %d, debit %d, credit %d, events %d, exceptions %d", entries, lines, debit, credit, events, exceptions)
	}
	if s := state(); s != "settled" {
		t.Errorf("final state %s", s)
	}
}

// Run the same script as `make demo` and check the numbers it prints.
func TestP6_06_DemoReproducesTraceShortfallAndCost(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	cmd := command(ctx, "bash", "../../scripts/demo.sh")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) } // let it clean up
	cmd.WaitDelay = 10 * time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{
		`idempotency_conflict`, `a previous worker stopped before recording the result; querying status`,
		`(?i)x-mock-submissions: 1\b`, `One posting, two balanced lines`, `contradictory_event\s+\|\s+12500\s+\|\s+12501`,
		`score 20, action pause`, `pilot_paused`, `returned \|\s+12500 \|\s+12500 \|\s+0 \|\s+2 \|`,
		`1 +40% +400000 +180000 +220000 +ok`, `7 +40% +400000 +260000 +140000 +ok`, `difference +CAD 63000\.00 +ok`,
	} {
		if !regexp.MustCompile(want).MatchString(out.String()) {
			t.Errorf("demo output lacks %q", want)
		}
	}
	if t.Failed() {
		fmt.Println(out.String())
	}
}

func TestP6_06_RecommendationUsesFixtureNumbers(t *testing.T) {
	memo, err := os.ReadFile("../../reports/recommendation.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ictional", "63,000", "771,000", "834,000", "80,000", "2,200.00", "Decision owner", "reverse"} {
		if !bytes.Contains(memo, []byte(want)) {
			t.Errorf("recommendation lacks %q", want)
		}
	}
}
