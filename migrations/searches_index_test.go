package migrations

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

var (
	publicSearchesIndex = regexp.MustCompile(`(?is)CREATE INDEX[^;]*\bON searches\s*\(\s*created_at DESC\b[^;]*\bWHERE private = false\b`)
	userSearchesIndex   = regexp.MustCompile(`(?is)CREATE INDEX[^;]*\bON searches\s*\(\s*user_id\s*,\s*created_at DESC\s*\)`)
)

func readMigrations(t *testing.T) map[string]string {
	t.Helper()
	names, err := fs.Glob(FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		b, err := fs.ReadFile(FS, name)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = string(b)
	}
	return out
}

// The anonymous home page and public search list filter on private = false and
// order by created_at DESC; without a matching index each request scans and
// sorts the whole searches table.
func TestPublicSearchesListingIsIndexed(t *testing.T) {
	for _, body := range readMigrations(t) {
		if publicSearchesIndex.MatchString(body) {
			return
		}
	}
	t.Fatal("no migration creates an index on searches (created_at DESC) WHERE private = false")
}

// The own-searches list filters on user_id and orders by created_at DESC.
func TestOwnSearchesListingIsIndexed(t *testing.T) {
	for _, body := range readMigrations(t) {
		if userSearchesIndex.MatchString(body) {
			return
		}
	}
	t.Fatal("no migration creates an index on searches (user_id, created_at DESC)")
}

// Postgres refuses CREATE INDEX CONCURRENTLY inside a transaction block.
func TestConcurrentIndexMigrationsRunOutsideTransaction(t *testing.T) {
	for name, body := range readMigrations(t) {
		if strings.Contains(strings.ToUpper(body), "CONCURRENTLY") && !strings.Contains(body, "-- +goose NO TRANSACTION") {
			t.Errorf("%s uses CONCURRENTLY without -- +goose NO TRANSACTION", name)
		}
	}
}
