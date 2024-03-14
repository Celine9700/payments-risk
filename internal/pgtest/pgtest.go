// Package pgtest runs temporary PostgreSQL clusters over Unix sockets only.
package pgtest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stablecoin-pilot/db"
)

var (
	socketDir string
	count     atomic.Int64
)

// Main starts a cluster for the test suite and shuts it down when the tests finish.
func Main(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) (code int) {
	dir, err := os.MkdirTemp("", "pilot-pg-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	data := filepath.Join(dir, "data")
	pg := func(name string, args ...string) error {
		if bin := os.Getenv("PG_BIN"); bin != "" {
			name = filepath.Join(bin, name)
		}
		// PostgreSQL inherits its output file. If we used a pipe, it would stay open.
		log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer log.Close()
		cmd := exec.Command(name, args...)
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Run(); err != nil {
			text, _ := os.ReadFile(log.Name())
			return fmt.Errorf("%s: %w\n%s", name, err, text)
		}
		return nil
	}
	if err = pg("initdb", "-D", data, "-U", "postgres", "-A", "trust", "-E", "UTF8", "--locale=C", "--no-sync"); err == nil {
		err = pg("pg_ctl", "-D", data, "-w", "-o", "-c listen_addresses='' -c fsync=off -c max_connections=300 -c timezone=UTC -k "+dir, "start")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() {
		if err := pg("pg_ctl", "-D", data, "-w", "-m", "immediate", "stop"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}()
	socketDir = dir
	return m.Run()
}

// DSN builds a connection string for the given database and user.
func DSN(name, user string) string {
	return fmt.Sprintf("host=%s dbname=%s user=%s", socketDir, name, user)
}

// New creates a migrated database and returns its name.
func New(t testing.TB) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("t%d", count.Add(1))
	admin := Conn(t, "postgres", "postgres")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, Conn(t, name, "postgres")); err != nil {
		t.Fatal(err)
	}
	return name
}

func Conn(t testing.TB, name, user string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(context.Background(), DSN(name, user))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func Pool(t testing.TB, name, user string) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), DSN(name, user)+" pool_max_conns=10")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}
