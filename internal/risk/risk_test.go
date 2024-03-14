package risk

import (
	"math"
	"math/big"
	"slices"
	"testing"
	"time"
)

var now = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func scenario(name string) []Observation {
	for _, s := range must(LoadScenarios()) {
		if s.Name == name {
			return s.At(now)
		}
	}
	panic(name)
}

func TestP6_04_ReferenceScoresAndPauseRules(t *testing.T) {
	policy, ref, scenarios := must(LoadPolicy()), must(LoadReference()), must(LoadScenarios())
	if policy.Version != ref.PolicyVersion || len(policy.Metrics) != len(ref.WeightsPct) || len(scenarios) != len(ref.Scores) || len(scenarios) == 0 {
		t.Fatal("policy or scenarios do not line up with the reference")
	}
	for i, m := range policy.Metrics {
		if m.WeightPct != ref.WeightsPct[i] {
			t.Errorf("%s weight %d, want %d", m.Name, m.WeightPct, ref.WeightsPct[i])
		}
	}
	for i, want := range ref.Scores {
		if scenarios[i].Name != want.Name {
			t.Fatalf("scenario %d is %q, want %q", i, scenarios[i].Name, want.Name)
		}
		obs := scenarios[i].At(now)
		d := policy.Evaluate(obs, now)
		if d.Action != want.Action || (d.Score == nil) != (want.Score == nil) ||
			d.Score != nil && d.Score.Cmp(big.NewRat(*want.Score, 1)) != 0 {
			t.Errorf("%s: score %s action %s, want %+v", want.Name, d.ScoreText(), d.Action, want)
		}
		for j, m := range policy.Metrics { // the raw values must map to the reference bands
			at := slices.IndexFunc(obs, func(o Observation) bool { return o.Metric == m.Name })
			if got := m.band(obs[at].Value); got != want.Bands[j] {
				t.Errorf("%s %s: band %d, want %d", want.Name, m.Name, got, want.Bands[j])
			}
		}
		fresh := !slices.ContainsFunc(d.Readings, func(r Reading) bool { return !r.Fresh })
		if fresh != want.Fresh {
			t.Errorf("%s: fresh %v, want %v", want.Name, fresh, want.Fresh)
		}
	}
}

func TestP6_04_BandEdgesAndHalfScores(t *testing.T) {
	policy := must(LoadPolicy())
	depth, price := policy.Metrics[0], policy.Metrics[1]
	for v, want := range map[int64]int64{20001: 0, 20000: 1, 10001: 1, 10000: 2, 0: 2} {
		if got := depth.band(v); got != want {
			t.Errorf("depth %d: band %d, want %d", v, got, want)
		}
	}
	for v, want := range map[int64]int64{24: 0, 25: 1, 99: 1, 100: 2} {
		if got := price.band(v); got != want {
			t.Errorf("price %d: band %d, want %d", v, got, want)
		}
	}
	obs := append(scenario("normal"), Observation{"price_deviation_bps", 30, "test", now})
	if got := policy.Evaluate(obs, now).ScoreText(); got != "12.5" {
		t.Errorf("25%% x band 1 x 50 = %s, want exactly 12.5", got)
	}
}

func TestP6_04_StaleMissingAndFutureDataWithholdTheScore(t *testing.T) {
	policy, good := must(LoadPolicy()), scenario("normal")
	if d := policy.Evaluate(good, now); !d.Green() {
		t.Fatalf("the normal scenario should be green: %+v", d)
	}
	for i := range good {
		var limit time.Duration
		for _, m := range append(policy.Metrics, policy.Gate) {
			if m.Name == good[i].Metric {
				limit = time.Duration(m.MaxAgeSeconds) * time.Second
			}
		}
		at := func(age time.Duration) Decision {
			obs := slices.Clone(good)
			obs[i].ObservedAt = now.Add(-age)
			return policy.Evaluate(obs, now)
		}
		if d := at(limit); !d.Green() {
			t.Errorf("%s exactly at its age limit should still count", good[i].Metric)
		}
		missing := policy.Evaluate(slices.Delete(slices.Clone(good), i, i+1), now)
		for name, d := range map[string]Decision{"stale": at(limit + time.Nanosecond), "future": at(-time.Second), "missing": missing} {
			if d.Action != Hold || d.Score != nil || d.Green() {
				t.Errorf("%s %s: action %s score %s green %v", name, good[i].Metric, d.Action, d.ScoreText(), d.Green())
			}
		}
	}
	closed := slices.Clone(good)
	closed[5].Value, closed[5].ObservedAt = 0, now.Add(-1000*time.Hour)
	if d := policy.Evaluate(closed, now); d.Action != Pause || d.Score != nil {
		t.Errorf("a failed gate must pause even when old: %s %s", d.Action, d.ScoreText())
	}
}

func TestP6_04_LiquidityGapsAndCashRoll(t *testing.T) {
	s := must(RunStudy())
	q := s.Reference.Liquidity
	if len(s.Gaps) != 9 {
		t.Fatalf("%d gaps, want 9", len(s.Gaps))
	}
	for i, g := range s.Gaps {
		if g.Cash != q.AvailableBy[g.Day] {
			t.Errorf("day %d cash %d, want %d", g.Day, g.Cash, q.AvailableBy[g.Day])
		}
		if want := q.Shortfalls[g.Day][i%3]; g.Shortfall.Cmp(big.NewRat(want, 1)) != 0 {
			t.Errorf("day %d at %d%%: shortfall %s, want %d", g.Day, g.Pct, g.Shortfall.RatString(), want)
		}
	}
	// Ten percent of 15 is 1.5. With 1 unit of cash, the missing half still counts.
	g := must(Stress(15, []int64{10}, []int{1}, func(int) int64 { return 1 }))
	if g[0].Shortfall.Cmp(big.NewRat(1, 2)) != 0 {
		t.Errorf("shortfall %s, want 1/2", g[0].Shortfall.RatString())
	}
	g = must(Stress(math.MaxInt64, []int64{100}, []int{1}, func(int) int64 { return 0 }))
	if g[0].Shortfall.Cmp(big.NewRat(math.MaxInt64, 1)) != 0 {
		t.Error("the largest balance must not overflow")
	}
	bad := s.Cash
	bad.Days = slices.Clone(bad.Days)
	bad.Days[2].Closing++
	if bad.reconcile() == nil {
		t.Error("a closing balance that does not follow from its flows was accepted")
	}
}

func TestP6_06_CostDifference(t *testing.T) {
	s := must(RunStudy())
	if s.Conventional != 77_100_000 || s.Managed != 83_400_000 || s.Managed-s.Conventional != s.Reference.Costs.Difference*100 {
		t.Errorf("costs in cents: conventional %d, managed %d", s.Conventional, s.Managed)
	}
	if _, err := Cost([3]int64{1, 1, math.MaxInt64}, 3, 2); err == nil {
		t.Error("cost overflow was not detected")
	}
}
