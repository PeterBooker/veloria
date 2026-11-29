package mcp

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"veloria/internal/index"
	"veloria/internal/manager"
	"veloria/internal/repo"
	"veloria/internal/testutil"
)

// mapCache is a synchronous cache.Cache, so a result stored by one search is
// a cache hit for the next one.
type mapCache struct {
	mu sync.Mutex
	m  map[string]any
}

func (c *mapCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *mapCache) Set(key string, value any, _ time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = value
}

func (c *mapCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

func (c *mapCache) Close() {}

func (c *mapCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.m)
}

// persistFixture is a DirectService on a manager with a result cache, a fake
// database that assigns an ID to each inserted search, and a fake result store.
type persistFixture struct {
	svc         *DirectService
	cache       *mapCache
	sql         *testutil.FakeSQL
	results     *testutil.FakeResultStorage
	engineCalls atomic.Int32
}

func newPersistFixture(t *testing.T) *persistFixture {
	t.Helper()

	f := &persistFixture{
		cache:   &mapCache{m: make(map[string]any)},
		results: &testutil.FakeResultStorage{},
	}
	f.sql = &testutil.FakeSQL{
		Query: func(query string, _ []any) ([]string, [][]any, error) {
			if strings.HasPrefix(query, `INSERT INTO "searches"`) {
				return []string{"id"}, [][]any{{uuid.NewString()}}, nil
			}
			return nil, nil, nil
		},
	}

	ds := &testutil.FakeDataSource{
		TypeVal: repo.TypePlugins,
		SearchFunc: func(context.Context, string, *index.SearchOptions, func(int, int)) ([]*repo.SearchResult, int, error) {
			f.engineCalls.Add(1)
			return []*repo.SearchResult{{Extension: testutil.SamplePlugin()}}, 1, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	m, err := manager.NewManager(ctx, zap.NewNop(), []repo.DataSource{ds}, 1, nil, nil, f.cache)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		m.Wait()
	})

	f.svc = NewDirectService(m, f.sql.GormDB(t), f.results)
	return f
}

func (f *persistFixture) inserts() int {
	n := 0
	for _, st := range f.sql.Statements() {
		if strings.HasPrefix(st.Query, `INSERT INTO "searches"`) {
			n++
		}
	}
	return n
}

func (f *persistFixture) search(t *testing.T, params SearchParams) string {
	t.Helper()

	id, _, err := f.svc.Search(context.Background(), params)
	if err != nil {
		t.Fatalf("search %q: %v", params.Query, err)
	}
	if id == "" {
		t.Fatalf("search %q returned no search ID", params.Query)
	}
	return id
}

func TestSearch_CacheHitReusesPersistedSearch(t *testing.T) {
	f := newPersistFixture(t)
	params := SearchParams{Query: "needle", Repo: "plugins"}

	first := f.search(t, params)
	for range 5 {
		if id := f.search(t, params); id != first {
			t.Errorf("cached search returned search ID %s, want the stored %s", id, first)
		}
	}

	if n := f.engineCalls.Load(); n != 1 {
		t.Fatalf("engine ran %d times, want 1 (the repeats must be cache hits)", n)
	}
	if n := f.inserts(); n != 1 {
		t.Errorf("stored %d searches rows for one cached query, want 1", n)
	}
	if n := len(f.results.Uploads()); n != 1 {
		t.Errorf("uploaded %d result objects for one cached query, want 1", n)
	}
}

func TestSearch_NewResultIsPersistedAgain(t *testing.T) {
	f := newPersistFixture(t)
	params := SearchParams{Query: "needle", Repo: "plugins"}

	first := f.search(t, params)

	other := f.search(t, SearchParams{Query: "needle", Repo: "plugins", CaseSensitive: true})
	if other == first {
		t.Error("a search with different options reused the search ID of another query")
	}

	f.cache.clear()
	fresh := f.search(t, params)
	if fresh == first {
		t.Error("a search the engine ran again reused the search ID stored for the expired result")
	}

	if n := f.engineCalls.Load(); n != 3 {
		t.Errorf("engine ran %d times, want 3", n)
	}
	if n := f.inserts(); n != 3 {
		t.Errorf("stored %d searches rows, want 3", n)
	}
}

func TestSearch_CacheKeyCollisionDoesNotShareSearchID(t *testing.T) {
	f := newPersistFixture(t)
	a := SearchParams{Query: "x", Repo: "plugins", FileMatch: "y:false:"}
	b := SearchParams{Query: "x:true:y", Repo: "plugins", CaseSensitive: true}

	idA := f.search(t, a)
	idB := f.search(t, b)
	if idB == idA {
		t.Errorf("query %q got the search ID stored for query %q", b.Query, a.Query)
	}
	if n := f.engineCalls.Load(); n != 2 {
		t.Errorf("engine ran %d times for two different queries, want 2", n)
	}
	if n := f.inserts(); n != 2 {
		t.Errorf("stored %d searches rows for two different queries, want 2", n)
	}
}
