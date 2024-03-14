// Package provider includes an HTTP client and a mock payment provider.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"stablecoin-pilot/internal/payments"
)

// Instruction is the request sent to the provider.
type Instruction struct {
	Key         string `json:"key"`
	Customer    string `json:"customer"`
	Payee       string `json:"payee"`
	Currency    string `json:"currency"`
	AmountMinor int64  `json:"amount_minor"`
}

// Answer gives the provider's status for a payment key.
type Answer struct {
	Status      string `json:"status"`
	Currency    string `json:"currency,omitempty"`
	AmountMinor int64  `json:"amount_minor,omitempty"`
}

type Client struct{ BaseURL string }

var httpClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c Client) Submit(ctx context.Context, j payments.Job) payments.Result {
	body, err := json.Marshal(Instruction{j.ProviderKey, j.Customer, j.Payee, j.Currency, j.AmountMinor})
	if err != nil {
		return unknown(err)
	}
	return c.call(ctx, http.MethodPost, "/payments", body)
}

func (c Client) Status(ctx context.Context, key string) payments.Result {
	return c.call(ctx, http.MethodGet, "/payments/"+key, nil)
}

func unknown(err error) payments.Result {
	return payments.Result{Kind: payments.ResultUnknown, Detail: "no usable answer: " + err.Error()}
}

// call returns an unknown result unless the provider sends a clear, valid answer.
func (c Client) call(ctx context.Context, method, path string, body []byte) payments.Result {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return unknown(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return unknown(err)
	}
	defer resp.Body.Close()
	var a Answer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&a); err != nil {
		return unknown(fmt.Errorf("HTTP %d: %w", resp.StatusCode, err))
	}
	r := payments.Result{Kind: a.Status, Currency: a.Currency, AmountMinor: a.AmountMinor, Detail: "lookup says " + a.Status}
	if method == http.MethodPost {
		r.Detail = "reply says " + a.Status
	}
	switch {
	case resp.StatusCode == http.StatusOK && (a.Status == payments.Accepted || a.Status == payments.Settled ||
		a.Status == payments.Returned || a.Status == payments.Rejected):
		return r
	case method == http.MethodGet && resp.StatusCode == http.StatusNotFound && a.Status == payments.ResultNotFound:
		return r
	case method == http.MethodGet && resp.StatusCode == http.StatusNotImplemented:
		r.Kind, r.Detail = payments.ResultNoLookup, "the provider offers no reliable status lookup"
		return r
	}
	return unknown(fmt.Errorf("HTTP %d with status %q", resp.StatusCode, a.Status))
}
