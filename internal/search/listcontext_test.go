package search

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"veloria/internal/repo"
	"veloria/internal/testutil"
)

type requestMarker struct{}

// contextPool fails every statement and records the ones that did not run
// under the request's context.
type contextPool struct {
	mu      sync.Mutex
	queries int
	unbound []string
}

func (p *contextPool) record(ctx context.Context, query string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries++
	if ctx.Value(requestMarker{}) == nil {
		p.unbound = append(p.unbound, query)
	}
}

func (p *contextPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	p.record(ctx, query)
	return nil, errNoDatabase
}

func (p *contextPool) ExecContext(ctx context.Context, query string, _ ...any) (sql.Result, error) {
	p.record(ctx, query)
	return nil, errNoDatabase
}

func (p *contextPool) QueryContext(ctx context.Context, query string, _ ...any) (*sql.Rows, error) {
	p.record(ctx, query)
	return nil, errNoDatabase
}

func (p *contextPool) QueryRowContext(ctx context.Context, query string, _ ...any) *sql.Row {
	p.record(ctx, query)
	return &sql.Row{}
}

// The public search list must stop querying when the request ends.
func TestListPageQueriesUseRequestContext(t *testing.T) {
	pool := &contextPool{}
	f := newSearchFixtureWith(t, pool, &testutil.FakeDataSource{TypeVal: repo.TypePlugins})

	r := httptest.NewRequest(http.MethodGet, "/searches?page=4", nil)
	r = r.WithContext(context.WithValue(r.Context(), requestMarker{}, true))
	ListPage(f.deps).ServeHTTP(httptest.NewRecorder(), r)

	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.queries == 0 {
		t.Fatal("list page ran no queries")
	}
	for _, q := range pool.unbound {
		t.Errorf("query ran without the request context: %s", q)
	}
}
