package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"

	"stablecoin-pilot/internal/money"
	"stablecoin-pilot/internal/payments"
	"stablecoin-pilot/internal/risk"
)

// replay prints every case beside its expected answer and fails on any difference.
func replay(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	dsn := dbFlag(fs)
	name := fs.String("apply", "", "record this scenario's observations and pause the pilot if the policy says so")
	fs.Parse(args)
	if *name != "" {
		return applyScenario(ctx, *dsn, *name)
	}
	policy, err := risk.LoadPolicy()
	if err != nil {
		return err
	}
	scenarios, err := risk.LoadScenarios()
	if err != nil {
		return err
	}
	study, err := risk.RunStudy()
	if err != nil {
		return err
	}
	ref := study.Reference
	var wrong []string
	check := func(label, got, want string) string {
		if got == want {
			return "ok"
		}
		wrong = append(wrong, fmt.Sprintf("%s: got %s, want %s", label, got, want))
		return "WRONG"
	}
	out := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(out, "Policy %s (fictional)\nscenario\tscore\taction\tcheck\twhy\n", policy.Version)
	if len(scenarios) != len(ref.Scores) {
		return errors.New("scenario count differs from the reference")
	}
	now := time.Now()
	for i, sc := range scenarios {
		d, want := policy.Evaluate(sc.At(now), now), ref.Scores[i]
		score := "withheld"
		if want.Score != nil {
			score = fmt.Sprint(*want.Score)
		}
		ok := check(sc.Name, sc.Name+" "+d.ScoreText()+" "+d.Action, want.Name+" "+score+" "+want.Action)
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", sc.Name, d.ScoreText(), d.Action, ok, strings.Join(d.Reasons, "; "))
	}
	fmt.Fprintf(out, "\nWithdrawal stress on %s (synthetic, minor units)\nday\twithdrawal\tdemand\tusable cash\tshortfall\tcheck\n",
		money.Format(ref.Currency, ref.Liquidity.BalanceMinor))
	for i, g := range study.Gaps {
		want := ref.Liquidity.Shortfalls[g.Day][i%len(ref.Liquidity.WithdrawalPct)]
		ok := check(fmt.Sprintf("day %d at %d%%", g.Day, g.Pct), g.Shortfall.RatString(), fmt.Sprint(want))
		fmt.Fprintf(out, "%d\t%d%%\t%s\t%d\t%s\t%s\n", g.Day, g.Pct, g.Demand.RatString(), g.Cash, g.Shortfall.RatString(), ok)
	}
	diff := study.Managed - study.Conventional
	ok := check("cost difference", fmt.Sprint(diff), fmt.Sprint(ref.Costs.Difference*100))
	fmt.Fprintf(out, "\nCost over %d years at %d instructions a year (fictional)\nconventional\t%s\nmanaged\t%s\ndifference\t%s\t%s\n",
		ref.Costs.Years, ref.Costs.AnnualVolume, money.Format("CAD", study.Conventional), money.Format("CAD", study.Managed), money.Format("CAD", diff), ok)
	if err := out.Flush(); err != nil {
		return err
	}
	if len(wrong) > 0 {
		return errors.New(strings.Join(wrong, "\n"))
	}
	return nil
}

// applyScenario saves the observations and any pause decision in one transaction.
// A later good result never restarts payments on its own.
func applyScenario(ctx context.Context, dsn, name string) error {
	policy, err := risk.LoadPolicy()
	if err != nil {
		return err
	}
	scenarios, err := risk.LoadScenarios()
	if err != nil {
		return err
	}
	for _, sc := range scenarios {
		if sc.Name != name {
			continue
		}
		pool, err := connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer pool.Close()
		now := time.Now()
		obs := sc.At(now)
		d := policy.Evaluate(obs, now)
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			for _, o := range obs {
				if _, err := tx.Exec(ctx, `INSERT INTO risk_observations (metric, value, source, observed_at) VALUES ($1,$2,$3,$4)`,
					o.Metric, o.Value, o.Source, o.ObservedAt); err != nil {
					return err
				}
			}
			if d.Action != risk.Pause {
				return nil
			}
			return payments.SetPaused(ctx, tx, "risk-policy", true, "policy "+d.Policy+": "+strings.Join(d.Reasons, "; "), d)
		})
		if err != nil {
			return err
		}
		fmt.Printf("scenario %q recorded: score %s, action %s. %s\n", name, d.ScoreText(), d.Action, strings.Join(d.Reasons, "; "))
		return nil
	}
	return fmt.Errorf("no scenario named %q", name)
}
