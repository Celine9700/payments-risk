package risk

import (
	"fmt"
	"math/big"

	"stablecoin-pilot/internal/money"
)

// Reference holds the expected results from payment-cases.json.
type Reference struct {
	Currency      string `json:"currency"`
	PolicyVersion string `json:"policy_version"`
	Payment       struct {
		AmountMinor    int64    `json:"amount_minor"`
		Creator        string   `json:"creator"`
		Approvers      []string `json:"approvers"`
		Authorizations int      `json:"expected_authorizations"`
		ProviderEvents []string `json:"provider_events"`
		BalanceEffects []int64  `json:"expected_balance_effects"`
		Postings       int      `json:"expected_postings"`
	} `json:"payment"`
	WeightsPct []int64 `json:"weights_pct"`
	Scores     []struct {
		Name         string  `json:"name"`
		Bands        []int64 `json:"bands"`
		Fresh        bool    `json:"fresh"`
		RedemptionOK bool    `json:"redemption_ok"`
		Score        *int64  `json:"score"`
		Action       string  `json:"action"`
	} `json:"scores"`
	Liquidity struct {
		BalanceMinor  int64           `json:"balance_minor"`
		AvailableBy   map[int]int64   `json:"available_minor_by_day"`
		WithdrawalPct []int64         `json:"withdrawal_pct"`
		Shortfalls    map[int][]int64 `json:"expected_shortfalls"`
	} `json:"liquidity"`
	Costs struct {
		Years        int64    `json:"years"`
		AnnualVolume int64    `json:"annual_volume"`
		Conventional [3]int64 `json:"conventional"` // setup, yearly fixed, cents per instruction
		Managed      [3]int64 `json:"managed"`
		Difference   int64    `json:"expected_difference"`
	} `json:"costs_cad"`
}

func LoadReference() (r Reference, err error) { return r, load("payment-cases.json", &r) }

// CashDay keeps issuer redemptions, market sales and spendable cash apart.
type CashDay struct {
	Day               int   `json:"day"`
	IssuerRedemptions int64 `json:"issuer_redemptions_minor"`
	MarketSales       int64 `json:"market_sales_minor"`
	Outflows          int64 `json:"outflows_minor"`
	Closing           int64 `json:"closing_minor"`
	Opening           int64 `json:"-"`
}

type CashRoll struct {
	Product  string    `json:"product"`
	Currency string    `json:"currency"`
	Opening  int64     `json:"opening_minor"`
	Days     []CashDay `json:"days"`
}

// LoadCashRoll checks that each day's opening cash and settled flows add up to its closing balance.
func LoadCashRoll() (CashRoll, error) {
	var c CashRoll
	if err := load("cashflow.json", &c); err != nil {
		return c, err
	}
	return c, c.reconcile()
}

func (c CashRoll) reconcile() error {
	cash, last := c.Opening, 0
	for i := range c.Days {
		d := &c.Days[i]
		if d.Day <= last || d.IssuerRedemptions < 0 || d.MarketSales < 0 || d.Outflows < 0 {
			return fmt.Errorf("cash day %d is out of order or has a negative flow", d.Day)
		}
		d.Opening = cash
		var err error
		for _, flow := range []int64{d.IssuerRedemptions, d.MarketSales, -d.Outflows} {
			if cash, err = money.Add(cash, flow); err != nil {
				return err
			}
		}
		if cash != d.Closing || cash < 0 {
			return fmt.Errorf("cash day %d closes at %d but its flows give %d", d.Day, d.Closing, cash)
		}
		last = d.Day
	}
	return nil
}

// AvailableOn returns the last closing balance through day, or the opening cash if no flows occurred.
func (c CashRoll) AvailableOn(day int) int64 {
	cash := c.Opening
	for _, d := range c.Days {
		if d.Day <= day {
			cash = d.Closing
		}
	}
	return cash
}

// Gap keeps demand and shortfall as exact fractions of a minor unit.
type Gap struct {
	Day               int
	Pct               int64
	Cash              int64
	Demand, Shortfall *big.Rat
}

// Stress applies each withdrawal percentage to a fixed balance at each horizon.
func Stress(balance int64, pcts []int64, days []int, cash func(day int) int64) ([]Gap, error) {
	if balance < 0 {
		return nil, fmt.Errorf("negative balance")
	}
	var out []Gap
	for _, day := range days {
		for _, pct := range pcts {
			if pct < 0 || pct > 100 {
				return nil, fmt.Errorf("withdrawal of %d%% is outside 0-100", pct)
			}
			g := Gap{Day: day, Pct: pct, Cash: cash(day), Shortfall: new(big.Rat)}
			g.Demand = new(big.Rat).Mul(new(big.Rat).SetInt64(balance), big.NewRat(pct, 100))
			if diff := new(big.Rat).Sub(g.Demand, new(big.Rat).SetInt64(g.Cash)); diff.Sign() > 0 {
				g.Shortfall = diff
			}
			out = append(out, g)
		}
	}
	return out, nil
}

// Cost takes setup and annual fees in dollars and per-payment fees in cents. It returns total cents.
func Cost(option [3]int64, years, volume int64) (int64, error) {
	setup, err := money.Mul(option[0], 100)
	if err != nil {
		return 0, err
	}
	fixed, err := money.Mul(option[1], 100)
	if err != nil {
		return 0, err
	}
	units, err := money.Mul(volume, option[2])
	if err != nil {
		return 0, err
	}
	yearly, err := money.Add(fixed, units)
	if err != nil {
		return 0, err
	}
	run, err := money.Mul(yearly, years)
	if err != nil {
		return 0, err
	}
	return money.Add(setup, run)
}

// Study collects liquidity gaps and costs for the reference cases.
type Study struct {
	Reference             Reference
	Cash                  CashRoll
	Gaps                  []Gap
	Conventional, Managed int64 // cents
}

var Horizons = []int{1, 7, 30}

func RunStudy() (s Study, err error) {
	if s.Reference, err = LoadReference(); err != nil {
		return s, err
	}
	if s.Cash, err = LoadCashRoll(); err != nil {
		return s, err
	}
	q, c := s.Reference.Liquidity, s.Reference.Costs
	if s.Gaps, err = Stress(q.BalanceMinor, q.WithdrawalPct, Horizons, s.Cash.AvailableOn); err != nil {
		return s, err
	}
	if s.Conventional, err = Cost(c.Conventional, c.Years, c.AnnualVolume); err != nil {
		return s, err
	}
	s.Managed, err = Cost(c.Managed, c.Years, c.AnnualVolume)
	return s, err
}
