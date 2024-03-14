package dashboard

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"stablecoin-pilot/internal/payments"
	"stablecoin-pilot/internal/pgtest"
	"stablecoin-pilot/internal/risk"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

var ctx = context.Background()

type fixture struct {
	*testing.T
	db    string
	store *payments.Store
	url   string
	now   time.Time
}

func start(t *testing.T) *fixture {
	t.Parallel()
	name := pgtest.New(t)
	f := &fixture{T: t, db: name, now: time.Now(), store: &payments.Store{DB: pgtest.Pool(t, name, "pilot_app")}}
	s := httptest.NewServer((&Server{DB: pgtest.Pool(t, name, "pilot_dash"), Now: func() time.Time { return f.now }}).Handler())
	t.Cleanup(s.Close)
	f.url = s.URL
	return f
}

func (f *fixture) get(path string) (int, string) {
	f.Helper()
	resp, err := http.Get(f.url + path)
	if err != nil {
		f.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		f.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func (f *fixture) observe(name string) {
	f.Helper()
	scenarios, err := risk.LoadScenarios()
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range scenarios {
		if s.Name == name {
			for _, o := range s.At(f.now) {
				if _, err := f.store.DB.Exec(ctx, `INSERT INTO risk_observations (metric, value, source, observed_at) VALUES ($1,$2,$3,$4)`,
					o.Metric, o.Value, o.Source, o.ObservedAt); err != nil {
					f.Fatal(err)
				}
			}
		}
	}
}

func TestP6_05_StaleObservationIsNeverGreen(t *testing.T) {
	for _, c := range []struct {
		scenario string
		later    time.Duration
		badge    string
	}{
		{"none", 0, "warning"}, // nothing observed at all
		{"normal", 0, "good"},
		{"normal", 5 * time.Minute, "warning"}, // the same price feed has gone stale
		{"normal", -time.Hour, "warning"},      // the feed is an hour ahead of us
		{"stress", 0, "warning"},
		{"stale", 0, "warning"},
		{"redemption failed", 0, "critical"},
		{"redemption failed", 48 * time.Hour, "critical"},
		{"both", 0, "critical"},
	} {
		t.Run(fmt.Sprintf("%s after %s", c.scenario, c.later), func(t *testing.T) {
			f := start(t)
			f.observe(c.scenario)
			f.now = f.now.Add(c.later)
			status, body := f.get("/")
			_, section, ok := strings.Cut(body, "Current risk decision")
			if status != 200 || !ok || !strings.Contains(section, `badge `+c.badge) {
				t.Errorf("HTTP %d, want badge %s in:\n%s", status, c.badge, section)
			}
			if c.badge != "good" && strings.Contains(body, "badge good") {
				t.Error("a green badge is on the page")
			}
			withheld := c.scenario == "none" || c.scenario == "stale" || c.scenario == "both" || c.later != 0
			if strings.Contains(section, "Score withheld") != withheld {
				t.Errorf("score withheld should be %v", withheld)
			}
		})
	}
}

func TestP6_05_ExceptionDrillDownShowsEscapedSources(t *testing.T) {
	f := start(t)
	const hostile = `<script>alert(1)</script>`
	c7 := payments.Identity{ID: "C7", Institution: "bank-a", CanCreate: true}
	id, _, err := f.store.Create(ctx, c7, hostile, payments.Request{Institution: "bank-a", Customer: "C7", Payee: "M2", Currency: "CAD", AmountMinor: 12500})
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"A", "B"} {
		if err := f.store.Approve(ctx, payments.Identity{ID: who, Institution: "bank-a", CanReview: true}, id); err != nil {
			t.Fatal(err)
		}
	}
	job, err := f.store.Claim(ctx, time.Minute)
	if err != nil || job == nil {
		t.Fatal(job, err)
	}
	if err := f.store.Record(ctx, *job, payments.Result{Kind: "accepted", Currency: "CAD", AmountMinor: 12500}, time.Minute); err != nil {
		t.Fatal(err)
	}
	e := payments.Event{EventID: hostile, ProviderKey: id, Type: "settled", Currency: "CAD", AmountMinor: 12500}
	for _, amount := range []int64{12500, 777} {
		e.AmountMinor = amount
		if _, err := f.store.ApplyEvent(ctx, "mock-provider", e, []byte(fmt.Sprintf(`raw %d "><img src=x>`, amount))); err != nil {
			t.Fatal(err)
		}
	}
	_, body := f.get("/")
	link := regexp.MustCompile(`href="(/exceptions/\d+)"`).FindStringSubmatch(body)
	if link == nil {
		t.Fatalf("no exception link on the overview:\n%s", body)
	}
	status, page := f.get(link[1])
	if status != 200 {
		t.Fatalf("drill-down: HTTP %d", status)
	}
	for _, want := range []string{
		"contradictory_event", "777", // the second event disagrees with the first
		"raw 12500", "raw 777", // both raw messages
		"debit", "credit", "customer:C7", "payee:M2", // journal
		"approval 2 of 2", "&lt;script&gt;", // history and the escaped event id
	} {
		if !strings.Contains(page, want) {
			t.Errorf("drill-down lacks %q", want)
		}
	}
	_, trace := f.get("/payments/" + id)
	for _, p := range []string{body, page, trace} {
		if strings.Contains(p, "<script") || strings.Contains(p, "<img") {
			t.Error("stored text reached the page as markup")
		}
	}
	for _, path := range []string{"/exceptions/999", "/exceptions/x", "/payments/x", "/nope"} {
		if status, _ := f.get(path); status != 404 {
			t.Errorf("%s: HTTP %d", path, status)
		}
	}
}

func TestP6_05_DashboardCannotWrite(t *testing.T) {
	f := start(t)
	conn := pgtest.Conn(t, f.db, "pilot_dash")
	for _, sql := range []string{
		`INSERT INTO risk_observations (metric, value, source, observed_at) VALUES ('m', 1, 's', now())`,
		`UPDATE pilot_control SET paused = false`, `UPDATE payments SET state = 'settled'`, `DELETE FROM exceptions`,
		`UPDATE exceptions SET resolved_at = now()`, `CREATE TABLE t (x int)`, `SELECT * FROM sessions`,
	} {
		if _, err := conn.Exec(ctx, sql); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	resp, err := http.Post(f.url+"/", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST: HTTP %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", f.url, nil)
	req.Host = "attacker.example"
	if resp, err = http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign host name: HTTP %d", resp.StatusCode)
	}
}

func TestP6_05_ReplayPageMatchesTheReference(t *testing.T) {
	f := start(t)
	status, page := f.get("/risk")
	if status != 200 {
		t.Fatalf("HTTP %d", status)
	}
	for _, want := range []string{
		"Score 60.", "Score 20.", "Score withheld.", "CAD 771000.00", "CAD 834000.00",
		"<td>1</td><td>40%</td><td>400000</td><td>180000</td><td>220000</td>",
		"<td>7</td><td>40%</td><td>400000</td><td>260000</td><td>140000</td>",
		"40% withdrawal: demand CAD 4000.00, met CAD 1800.00, unmet CAD 2200.00",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("replay page lacks %q", want)
		}
	}
	if n := strings.Count(page, "badge good"); n != 1 {
		t.Errorf("%d green scenarios, want only the normal one", n)
	}
}
