package tasks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"veloria/internal/storage"
	"veloria/internal/testutil"
)

// expiredSearches answers the retention query with the given batches of
// search IDs, one batch per query, and records each row delete together with
// the result objects deleted before it.
type expiredSearches struct {
	sql     *testutil.FakeSQL
	results *testutil.FakeResultStorage

	mu           sync.Mutex
	batches      [][]string
	deletedRows  [][]string
	deletedFirst [][]string
}

func newExpiredSearches(batches ...[]string) *expiredSearches {
	e := &expiredSearches{batches: batches, results: &testutil.FakeResultStorage{}}
	e.sql = &testutil.FakeSQL{
		Query: func(query string, _ []any) ([]string, [][]any, error) {
			if !strings.HasPrefix(query, `SELECT "id" FROM "searches"`) {
				return nil, nil, nil
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if len(e.batches) == 0 {
				return []string{"id"}, nil, nil
			}
			batch := e.batches[0]
			e.batches = e.batches[1:]
			rows := make([][]any, len(batch))
			for i, id := range batch {
				rows[i] = []any{id}
			}
			return []string{"id"}, rows, nil
		},
		Exec: func(query string, args []any) (int64, error) {
			if !strings.HasPrefix(query, `DELETE FROM "searches"`) {
				return 0, nil
			}
			ids := make([]string, len(args))
			for i, a := range args {
				ids[i], _ = a.(string)
			}
			e.mu.Lock()
			e.deletedRows = append(e.deletedRows, ids)
			e.deletedFirst = append(e.deletedFirst, e.results.Deletes())
			e.mu.Unlock()
			return int64(len(ids)), nil
		},
	}
	return e
}

func (e *expiredSearches) run(t *testing.T, retentionDays int) error {
	t.Helper()
	job := DeleteExpiredSearches(e.sql.GormDB(t), func() storage.ResultStorage { return e.results }, retentionDays, zap.NewNop())
	return job(context.Background())
}

func (e *expiredSearches) selects() []testutil.FakeStatement {
	var out []testutil.FakeStatement
	for _, st := range e.sql.Statements() {
		if strings.HasPrefix(st.Query, `SELECT "id" FROM "searches"`) {
			out = append(out, st)
		}
	}
	return out
}

func newIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	return ids
}

func TestDeleteExpiredSearches_DeletesAnonymousSearchesAndResults(t *testing.T) {
	ids := newIDs(2)
	e := newExpiredSearches(ids)

	start := time.Now()
	if err := e.run(t, 90); err != nil {
		t.Fatal(err)
	}

	selects := e.selects()
	if len(selects) != 1 {
		t.Fatalf("ran %d retention queries, want 1: %v", len(selects), selects)
	}
	q := selects[0]
	if !strings.Contains(q.Query, "user_id IS NULL") {
		t.Errorf("retention query %q does not keep searches owned by a user", q.Query)
	}
	if !strings.Contains(q.Query, "created_at <") {
		t.Errorf("retention query %q does not filter on age", q.Query)
	}
	cutoff, ok := q.Args[0].(time.Time)
	if !ok {
		t.Fatalf("retention query cutoff = %#v, want a time", q.Args[0])
	}
	if want := start.AddDate(0, 0, -90); cutoff.Sub(want).Abs() > time.Minute {
		t.Errorf("cutoff = %s, want 90 days ago (%s)", cutoff, want)
	}

	if got := e.results.Deletes(); !slices.Equal(got, ids) {
		t.Errorf("deleted result objects %v, want %v", got, ids)
	}
	if len(e.deletedRows) != 1 || !slices.Equal(e.deletedRows[0], ids) {
		t.Fatalf("deleted rows %v, want one delete of %v", e.deletedRows, ids)
	}
	for _, st := range e.sql.Statements() {
		if strings.HasPrefix(st.Query, `DELETE FROM "searches"`) && !strings.Contains(st.Query, "user_id IS NULL") {
			t.Errorf("row delete %q does not keep searches owned by a user", st.Query)
		}
	}
	if !slices.Equal(e.deletedFirst[0], ids) {
		t.Errorf("result objects deleted before the rows = %v, want %v", e.deletedFirst[0], ids)
	}
}

func TestDeleteExpiredSearches_WorksThroughBatches(t *testing.T) {
	full := newIDs(searchRetentionBatch)
	rest := newIDs(3)
	e := newExpiredSearches(full, rest)

	if err := e.run(t, 30); err != nil {
		t.Fatal(err)
	}

	if len(e.deletedRows) != 2 {
		t.Fatalf("ran %d row deletes, want 2", len(e.deletedRows))
	}
	if n := len(e.results.Deletes()); n != len(full)+len(rest) {
		t.Errorf("deleted %d result objects, want %d", n, len(full)+len(rest))
	}
	if n := len(e.selects()); n != 2 {
		t.Errorf("ran %d retention queries, want 2 (a short batch ends the run)", n)
	}
}

func TestDeleteExpiredSearches_KeepsRowsWhenResultDeleteFails(t *testing.T) {
	e := newExpiredSearches(newIDs(2))
	e.results.DeleteErr = errors.New("storage unavailable")

	if err := e.run(t, 90); err == nil {
		t.Error("run succeeded although a result object could not be deleted")
	}
	if len(e.deletedRows) != 0 {
		t.Errorf("deleted rows %v whose result objects may remain", e.deletedRows)
	}
}

func TestDeleteExpiredSearches_WaitsForStorage(t *testing.T) {
	e := newExpiredSearches(newIDs(1))
	job := DeleteExpiredSearches(e.sql.GormDB(t), func() storage.ResultStorage { return nil }, 90, zap.NewNop())

	if err := job(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := e.sql.Statements(); len(st) != 0 {
		t.Errorf("ran %v without result storage, want nothing", st)
	}
}
