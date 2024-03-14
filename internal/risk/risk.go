// Package risk scores the fictional pilot's inputs. It cannot send payments.
package risk

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"stablecoin-pilot/fixtures"
)

const (
	Review = "review" // a person decides whether to proceed
	Hold   = "hold"   // stale or missing data means no score
	Pause  = "pause"  // the redemption gate failed
)

type Metric struct {
	Name          string `json:"name"`
	Label         string `json:"label"`
	WeightPct     int64  `json:"weight_pct"`
	LowerIsWorse  bool   `json:"lower_is_worse"`
	Band1At       int64  `json:"band1_at"`
	Band2At       int64  `json:"band2_at"`
	MaxAgeSeconds int64  `json:"max_age_seconds"`
}

func (m Metric) band(v int64) int64 {
	worse := func(limit int64) bool {
		if m.LowerIsWorse {
			return v <= limit
		}
		return v >= limit
	}
	switch {
	case worse(m.Band2At):
		return 2
	case worse(m.Band1At):
		return 1
	}
	return 0
}

type Policy struct {
	Version string   `json:"version"`
	Metrics []Metric `json:"metrics"`
	Gate    Metric   `json:"redemption_gate"`
}

func LoadPolicy() (Policy, error) {
	var p Policy
	if err := load("policy.json", &p); err != nil {
		return p, err
	}
	var sum int64
	for _, m := range append([]Metric{p.Gate}, p.Metrics...) {
		if m.Name == "" || m.WeightPct < 0 || m.MaxAgeSeconds <= 0 {
			return p, fmt.Errorf("policy metric %q is incomplete", m.Name)
		}
		sum += m.WeightPct
	}
	if sum != 100 {
		return p, fmt.Errorf("policy weights sum to %d, not 100", sum)
	}
	return p, nil
}

type Observation struct {
	Metric     string    `json:"metric"`
	Value      int64     `json:"value"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
}

// Reading is one policy metric with the observation used for it.
type Reading struct {
	Metric string `json:"metric"`
	Label  string `json:"label"`
	Value  int64  `json:"value"`
	Source string `json:"source"`
	Age    string `json:"age"`
	Band   *int64 `json:"band"` // nil for the gate and for stale or missing data
	Fresh  bool   `json:"fresh"`
}

type Decision struct {
	Policy   string    `json:"policy"`
	At       time.Time `json:"at"`
	Action   string    `json:"action"`
	Score    *big.Rat  `json:"score"` // nil when withheld
	Reasons  []string  `json:"reasons"`
	Readings []Reading `json:"readings"`
}

// ScoreText needs at most one decimal place because scores come in half points.
func (d Decision) ScoreText() string {
	switch {
	case d.Score == nil:
		return "withheld"
	case d.Score.IsInt():
		return d.Score.Num().String()
	}
	return d.Score.FloatString(1)
}

// Green is true only for fresh, complete data with an open gate and every band at zero.
func (d Decision) Green() bool { return d.Action == Review && d.Score != nil && d.Score.Sign() == 0 }

// Evaluate uses the newest reading for each metric. Every metric is required.
// A missing reading or a timestamp in the future counts as stale.
func (p Policy) Evaluate(obs []Observation, now time.Time) Decision {
	latest := map[string]Observation{}
	for _, o := range obs {
		if prev, ok := latest[o.Metric]; !ok || !o.ObservedAt.Before(prev.ObservedAt) {
			latest[o.Metric] = o
		}
	}
	d := Decision{Policy: p.Version, At: now.UTC(), Action: Review}
	allFresh := true
	read := func(m Metric) (Observation, bool) {
		o, ok := latest[m.Name]
		r := Reading{Metric: m.Name, Label: m.Label, Value: o.Value, Source: o.Source, Age: "missing"}
		if ok {
			age := now.Sub(o.ObservedAt)
			r.Age = age.Round(time.Second).String()
			r.Fresh = age >= 0 && age <= time.Duration(m.MaxAgeSeconds)*time.Second
		}
		if !r.Fresh {
			allFresh = false
			d.Reasons = append(d.Reasons, fmt.Sprintf("%s is stale or missing (age %s, limit %s)", m.Name, r.Age, time.Duration(m.MaxAgeSeconds)*time.Second))
		}
		d.Readings = append(d.Readings, r)
		return o, r.Fresh
	}
	var weighted int64
	for _, m := range p.Metrics {
		o, fresh := read(m)
		if fresh {
			b := m.band(o.Value)
			d.Readings[len(d.Readings)-1].Band = &b
			weighted += m.WeightPct * b
		}
	}
	gate, _ := read(p.Gate)
	if allFresh {
		d.Score = big.NewRat(weighted*50, 100) // weighted average of bands 0-2, times 50
	} else {
		d.Action = Hold
	}
	// A failed gate still pauses payments when the report gets old. Age alone cannot reopen it.
	if gate.Metric != "" && gate.Value != 1 {
		d.Action = Pause
		d.Reasons = append([]string{"redemption gate failed"}, d.Reasons...)
	}
	return d
}

type Scenario struct {
	Name         string `json:"name"`
	Observations []struct {
		Metric     string `json:"metric"`
		Value      int64  `json:"value"`
		Source     string `json:"source"`
		AgeSeconds int64  `json:"age_seconds"`
	} `json:"observations"`
}

// At converts each observation's age into a timestamp relative to now.
func (s Scenario) At(now time.Time) []Observation {
	var out []Observation
	for _, o := range s.Observations {
		out = append(out, Observation{o.Metric, o.Value, o.Source, now.Add(-time.Duration(o.AgeSeconds) * time.Second)})
	}
	return out
}

func LoadScenarios() ([]Scenario, error) {
	var f struct {
		Scenarios []Scenario `json:"scenarios"`
	}
	err := load("observations.json", &f)
	return f.Scenarios, err
}

func load(name string, dst any) error {
	b, err := fixtures.FS.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return errors.Join(fmt.Errorf("fixture %s", name), err)
	}
	return nil
}
