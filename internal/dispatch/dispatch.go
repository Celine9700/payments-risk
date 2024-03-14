// Package dispatch runs the outbox worker.
package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"stablecoin-pilot/internal/payments"
)

// Provider submits payments and checks status. Both calls must return a Result by the time ctx ends.
type Provider interface {
	Submit(ctx context.Context, job payments.Job) payments.Result
	Status(ctx context.Context, providerKey string) payments.Result
}

type Worker struct {
	Store    *payments.Store
	Provider Provider
	Timeout  time.Duration // per provider call
	Lease    time.Duration // must exceed Timeout
	Retry    time.Duration // first backoff step and idle poll interval
}

// Step claims and finishes at most one job. The provider call runs outside any transaction.
func (w *Worker) Step(ctx context.Context) (worked bool, err error) {
	job, err := w.Store.Claim(ctx, w.Lease)
	if err != nil || job == nil {
		return false, err
	}
	call, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()
	var r payments.Result
	if job.Submit {
		r = w.Provider.Submit(call, *job)
	} else {
		r = w.Provider.Status(call, job.ProviderKey)
	}
	slog.Info("provider call", "key", job.ProviderKey, "submit", job.Submit, "result", r.Kind, "detail", r.Detail)
	return true, w.Store.Record(ctx, *job, r, w.Retry)
}

// Run works until ctx ends. It logs errors and retries jobs under a lease.
func (w *Worker) Run(ctx context.Context) error {
	if w.Lease <= w.Timeout || w.Timeout <= 0 || w.Retry <= 0 {
		return errors.New("need lease > timeout > 0 and retry > 0")
	}
	for ctx.Err() == nil {
		worked, err := w.Step(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("worker step failed", "err", err)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(w.Retry):
		}
	}
	return nil
}
