package dashboard

import (
	"fmt"

	"stablecoin-pilot/internal/money"
	"stablecoin-pilot/internal/risk"
)

// Convert amounts to SVG units only when drawing the chart.
const (
	plotLeft, plotWidth = 90, 480
	rowTop, rowHeight   = 44, 30
	barHeight           = 18
)

type bar struct {
	Label            string
	Y, TextY, HitY   int64
	MetWidth, UnmetX int64
	Unmet            string // SVG path, empty when every request is met
	TipX             int64
	TipLabel         string
	Readout          string
}

type panel struct {
	Title, CashLabel string
	CashX            int64
	Bars             []bar
}

func panels(s risk.Study) []panel {
	cur := s.Reference.Currency
	most := int64(1)
	for _, g := range s.Gaps {
		most = max(most, minor(g.Demand.FloatString(0)), g.Cash)
	}
	x := func(v int64) int64 { return v * plotWidth / most } // the sample amounts fit in int64 even after scaling
	var out []panel
	for i, g := range s.Gaps {
		if i == 0 || s.Gaps[i-1].Day != g.Day {
			out = append(out, panel{Title: fmt.Sprintf("Day %d", g.Day), CashX: plotLeft + x(g.Cash),
				CashLabel: "Usable cash " + money.Format(cur, g.Cash)})
		}
		p := &out[len(out)-1]
		demand, unmet := minor(g.Demand.FloatString(0)), minor(g.Shortfall.FloatString(0))
		y := int64(rowTop + rowHeight*len(p.Bars))
		b := bar{Label: fmt.Sprintf("%d%%", g.Pct), Y: y, TextY: y + 13, HitY: y - (rowHeight-barHeight)/2, MetWidth: x(demand - unmet),
			Readout: fmt.Sprintf("%d%% withdrawal: demand %s, met %s, unmet %s", g.Pct,
				money.Format(cur, demand), money.Format(cur, demand-unmet), money.Format(cur, unmet))}
		if unmet > 0 {
			left, right := plotLeft+b.MetWidth+2, plotLeft+x(demand)
			b.Unmet = fmt.Sprintf("M%d %dH%dq4 0 4 4v%dq0 4 -4 4H%dz", left, y, right-4, barHeight-8, left)
			b.TipX, b.TipLabel = right+8, money.Format(cur, unmet)
		}
		p.Bars = append(p.Bars, b)
	}
	return out
}

func minor(s string) (v int64) {
	// Only the chart uses rounded amounts. Demand cannot exceed the int64 balance.
	fmt.Sscan(s, &v)
	return v
}
