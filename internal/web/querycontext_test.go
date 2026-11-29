package web

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"veloria/internal/config"
	"veloria/internal/manager"
	"veloria/internal/repo"
	"veloria/internal/service"
	"veloria/internal/testutil"
)

type requestMarker struct{}

var errQueryContextNoDB = errors.New("no database in this test")

// contextPool is a gorm.ConnPool that fails every statement and records
// whether each one ran under the request's context.
type contextPool struct {
	mu      sync.Mutex
	queries []string
	unbound []string
}

func (p *contextPool) record(ctx context.Context, query string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = append(p.queries, query)
	if ctx.Value(requestMarker{}) == nil {
		p.unbound = append(p.unbound, query)
	}
}

func (p *contextPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	p.record(ctx, query)
	return nil, errQueryContextNoDB
}

func (p *contextPool) ExecContext(ctx context.Context, query string, _ ...any) (sql.Result, error) {
	p.record(ctx, query)
	return nil, errQueryContextNoDB
}

func (p *contextPool) QueryContext(ctx context.Context, query string, _ ...any) (*sql.Rows, error) {
	p.record(ctx, query)
	return nil, errQueryContextNoDB
}

func (p *contextPool) QueryRowContext(ctx context.Context, query string, _ ...any) *sql.Row {
	p.record(ctx, query)
	return &sql.Row{}
}

func (p *contextPool) assertBound(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queries) == 0 {
		t.Fatal("handler ran no queries")
	}
	for _, q := range p.unbound {
		t.Errorf("query ran without the request context: %s", q)
	}
}

func newContextDeps(t *testing.T) (*Deps, *contextPool) {
	t.Helper()
	pool := &contextPool{}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var sources []repo.DataSource
	for _, typ := range []repo.ExtensionType{repo.TypePlugins, repo.TypeThemes, repo.TypeCores} {
		sources = append(sources, &testutil.FakeDataSource{TypeVal: typ})
	}
	m, err := manager.NewTestManager(testutil.NopLogger(), sources)
	if err != nil {
		t.Fatal(err)
	}
	reg := &service.Registry{}
	reg.SetDB(db, nil)
	reg.SetManager(m)
	return NewDeps(reg, nil, &config.Config{}), pool
}

func serveWithMarker(h http.Handler, target string) {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r = r.WithContext(context.WithValue(r.Context(), requestMarker{}, true))
	h.ServeHTTP(httptest.NewRecorder(), r)
}

// Queries must stop when the request ends, so they run under its context.
func TestHomePageQueriesUseRequestContext(t *testing.T) {
	d, pool := newContextDeps(t)
	serveWithMarker(HomePage(d), "/")
	pool.assertBound(t)
}

func TestDataSourceItemsQueriesUseRequestContext(t *testing.T) {
	for _, typ := range []string{"plugins", "themes", "cores"} {
		t.Run(typ, func(t *testing.T) {
			d, pool := newContextDeps(t)
			serveWithMarker(DataSourceItemsPartial(d, typ), "/data-sources/"+typ+"/items?page=3&search=x")
			pool.assertBound(t)
		})
	}
}
