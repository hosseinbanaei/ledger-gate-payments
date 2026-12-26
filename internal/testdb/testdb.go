// Package testdb gives each test its own migrated database.
package testdb

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"ledgergate/internal/store"

	"github.com/jackc/pgx/v5/pgxpool"
)

// New skips the test when LG_TEST_DATABASE_URL is not set. The role must be able to create databases.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	admin := os.Getenv("LG_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("LG_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	root, err := store.Open(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.ToLower(store.NewID("test"))
	if _, err := root.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := store.Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = root.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		root.Close()
	})
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}
