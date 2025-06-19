// Command pilot runs a mock payment system. One binary handles the API, worker,
// provider, risk replay and dashboard.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stablecoin-pilot/db"
	"stablecoin-pilot/internal/dashboard"
	"stablecoin-pilot/internal/dispatch"
	"stablecoin-pilot/internal/payments"
	"stablecoin-pilot/internal/provider"
)

const usage = `usage: pilot <command> [flags]
  setup      apply migrations and the fictional identities (owner role)
  session    issue a test session token for one identity (owner role)
  api        serve /v1
  worker     deliver approved payments
  provider   run the mock provider
  replay     check the risk, liquidity and cost cases; -apply records a scenario
  dashboard  serve the read-only pages`

const providerName = "mock-provider"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	commands := map[string]func(context.Context, []string) error{
		"setup": setup, "session": session, "api": api, "worker": worker,
		"provider": mock, "replay": replay, "dashboard": dash,
	}
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := commands[os.Args[1]](ctx, os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "pilot "+os.Args[1]+":", err)
		os.Exit(1)
	}
}

func dbFlag(fs *flag.FlagSet) *string {
	return fs.String("db", os.Getenv("PILOT_DB"), "PostgreSQL connection string (default $PILOT_DB)")
}

func setup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	dsn := dbFlag(fs)
	fs.Parse(args)
	conn, err := pgx.Connect(ctx, *dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return db.Migrate(ctx, conn)
}

func session(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("session", flag.ExitOnError)
	dsn := dbFlag(fs)
	identity := fs.String("identity", "", "a fictional identity, such as C7, A, B or OPS")
	ttl := fs.Duration("ttl", 8*time.Hour, "lifetime")
	fs.Parse(args)
	conn, err := pgx.Connect(ctx, *dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	if _, err := conn.Exec(ctx, `INSERT INTO sessions (token_hash, identity, expires_at) VALUES ($1, $2, now() + $3::interval)`,
		hash[:], *identity, *ttl); err != nil {
		return err
	}
	fmt.Println(token)
	return nil
}

func webhookSecret() ([]byte, error) {
	s := os.Getenv("PILOT_WEBHOOK_SECRET")
	if len(s) < 32 {
		return nil, errors.New("PILOT_WEBHOOK_SECRET must hold at least 32 characters")
	}
	return []byte(s), nil
}

func api(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("api", flag.ExitOnError)
	dsn, addr := dbFlag(fs), fs.String("addr", "127.0.0.1:8080", "listen address")
	fs.Parse(args)
	secret, err := webhookSecret()
	if err != nil {
		return err
	}
	pool, err := connect(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	return serve(ctx, *addr, (&payments.Store{DB: pool}).Handler(providerName, secret))
}

func worker(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	dsn := dbFlag(fs)
	url := fs.String("provider", "http://127.0.0.1:8081", "provider base URL")
	timeout := fs.Duration("timeout", 5*time.Second, "limit for one provider call")
	lease := fs.Duration("lease", 15*time.Second, "job lease; must exceed -timeout")
	retry := fs.Duration("retry", time.Second, "poll interval and first backoff step")
	fs.Parse(args)
	pool, err := connect(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	w := dispatch.Worker{Store: &payments.Store{DB: pool}, Provider: provider.Client{BaseURL: *url},
		Timeout: *timeout, Lease: *lease, Retry: *retry}
	return w.Run(ctx)
}

func mock(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("provider", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:8081", "listen address")
	events := fs.String("events", "http://127.0.0.1:8080/v1/provider/events", "where signed events are sent")
	delay := fs.Duration("delay", 0, "wait after accepting a payment, before answering")
	duplicates := fs.Int("duplicates", 1, "deliveries of each event")
	noLookup := fs.Bool("no-lookup", false, "refuse status queries")
	fs.Parse(args)
	secret, err := webhookSecret()
	if err != nil {
		return err
	}
	m := &provider.Mock{EventURL: *events, Secret: secret, Delay: *delay, Duplicates: *duplicates, NoLookup: *noLookup}
	return serve(ctx, *addr, m.Handler())
}

func dash(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("dashboard", flag.ExitOnError)
	dsn, addr := dbFlag(fs), fs.String("addr", "127.0.0.1:8082", "listen address")
	fs.Parse(args)
	pool, err := connect(ctx, *dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	return serve(ctx, *addr, (&dashboard.Server{DB: pool, Now: time.Now}).Handler())
}

func connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if dsn == "" {
		return nil, errors.New("-db or PILOT_DB is required")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// serve runs until ctx ends. There is no TLS, so it only binds loopback addresses.
func serve(ctx context.Context, addr string, h http.Handler) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to listen on %q: only loopback IPs are allowed", addr)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	slog.Info("listening", "addr", l.Addr().String())
	srv := &http.Server{Handler: h, ReadTimeout: 10 * time.Second, WriteTimeout: time.Minute, IdleTimeout: time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	bye, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(bye)
}
