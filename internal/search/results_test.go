package search

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"veloria/internal/cache"
	"veloria/internal/config"
	"veloria/internal/index"
	"veloria/internal/manager"
	searchmodel "veloria/internal/search/model"
	"veloria/internal/service"
	"veloria/internal/web"
)

// completedSearchDB is a database/sql driver that answers every search row
// lookup with a completed plugins search for the id it was asked about.
type completedSearchDB struct{}

func (d completedSearchDB) Connect(context.Context) (driver.Conn, error) { return completedConn{}, nil }
func (d completedSearchDB) Driver() driver.Driver                        { return d }
func (d completedSearchDB) Open(string) (driver.Conn, error)             { return completedConn{}, nil }

type completedConn struct{}

func (completedConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepared statements are not supported in this test")
}
func (completedConn) Close() error { return nil }
func (completedConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transactions are not supported in this test")
}

func (completedConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.HasPrefix(query, `SELECT * FROM "searches"`) || len(args) == 0 {
		return nil, errors.New("unexpected query in this test: " + query)
	}
	return &searchRows{id: fmt.Sprint(args[0].Value)}, nil
}

type searchRows struct {
	id   string
	done bool
}

func (r *searchRows) Columns() []string { return []string{"id", "status", "repo"} }
func (r *searchRows) Close() error      { return nil }
func (r *searchRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.id
	dest[1] = searchmodel.StatusCompleted
	dest[2] = "plugins"
	return nil
}

// countingStorage serves one stored result for every search id and counts the
// downloads. Downloads wait on gate when it is set.
type countingStorage struct {
	nopStorage
	data      []byte
	gate      chan struct{}
	downloads atomic.Int64
}

func newCountingStorage(t *testing.T, resp *manager.SearchResponse) *countingStorage {
	t.Helper()
	data, err := proto.Marshal(searchmodel.SearchResponseToProto(resp))
	require.NoError(t, err)
	return &countingStorage{data: data}
}

func (s *countingStorage) DownloadResult(ctx context.Context, _ string, result proto.Message) error {
	s.downloads.Add(1)
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return proto.Unmarshal(s.data, result)
}

// limitedCache is a synchronous cache that, like the production cache, does
// not store a value larger than maxEntry bytes.
type limitedCache struct {
	*fakeCache
	maxEntry int64
}

func (c *limitedCache) Set(key string, value any, ttl time.Duration) {
	if s, ok := value.(cache.Sizer); ok && s.CacheSize() > c.maxEntry {
		c.Delete(key)
		return
	}
	c.fakeCache.Set(key, value, ttl)
}

func sampleResponse(extensions int) *manager.SearchResponse {
	resp := &manager.SearchResponse{Total: extensions}
	for i := range extensions {
		resp.Results = append(resp.Results, &manager.SearchResult{
			Slug:           fmt.Sprintf("plugin-%d", i),
			Name:           fmt.Sprintf("Plugin %d", i),
			Version:        "1.0.0",
			ActiveInstalls: 1000 - i,
			TotalMatches:   1,
			Matches: []*index.FileMatch{{
				Filename: "plugin.php",
				Matches:  []*index.Match{{LineNumber: 1, Line: strings.Repeat("x", 200)}},
			}},
		})
	}
	return resp
}

func newResultDeps(t *testing.T, st *countingStorage, c cache.Cache) *web.Deps {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sql.OpenDB(completedSearchDB{})}), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	reg := &service.Registry{}
	reg.SetDB(db, nil)
	reg.SetS3(st)
	return web.NewDeps(reg, c, &config.Config{})
}

func getResult(d *web.Deps, path string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	r.Get("/search/{uuid}/extensions", SearchExtensionsPartial(d))
	r.Get("/search/{uuid}/extension/{slug}", ExtensionResultsPage(d))
	r.Get("/search/{uuid}/export", ExportCSV(d))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// Requests for one search that arrive together share a single download and
// decode of its stored result.
func TestResultReads_ConcurrentRequestsShareOneDownload(t *testing.T) {
	st := newCountingStorage(t, sampleResponse(30))
	st.gate = make(chan struct{})
	d := newResultDeps(t, st, nil)
	id := uuid.NewString()

	const requests = 8
	var wg sync.WaitGroup
	codes := make([]int, requests)
	for i := range requests {
		wg.Go(func() {
			codes[i] = getResult(d, "/search/"+id+"/extensions").Code
		})
	}
	require.Eventually(t, func() bool { return st.downloads.Load() >= 1 }, 5*time.Second, time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	close(st.gate)
	wg.Wait()

	for i, code := range codes {
		assert.Equal(t, http.StatusOK, code, "request %d", i)
	}
	assert.Equal(t, int64(1), st.downloads.Load(), "concurrent reads of one search should share one download")
}

// Repeated reads of a result that fits the cache are served from it, whichever
// of the result routes they use.
func TestResultReads_RepeatedRequestsUseCache(t *testing.T) {
	st := newCountingStorage(t, sampleResponse(30))
	d := newResultDeps(t, st, newFakeCache())
	id := uuid.NewString()

	paths := []string{
		"/search/" + id + "/extensions",
		"/search/" + id + "/extensions?search=plugin-1&page=1",
		"/search/" + id + "/extension/plugin-3",
		"/search/" + id + "/export",
		"/search/" + id + "/extensions?page=2",
		"/search/" + id + "/extension/plugin-7",
	}
	for _, p := range paths {
		w := getResult(d, p)
		require.Equal(t, http.StatusOK, w.Code, p)
	}
	assert.Equal(t, int64(1), st.downloads.Load())
}

// When the full result is too large for the cache, the extension list is
// still cached on its own, so filtering and paging do not decode it again.
func TestResultReads_ExtensionListCachedWhenResultIsNot(t *testing.T) {
	resp := sampleResponse(200)
	limit := resp.CacheSize() / 2

	st := newCountingStorage(t, resp)
	d := newResultDeps(t, st, &limitedCache{fakeCache: newFakeCache(), maxEntry: limit})
	id := uuid.NewString()

	for _, q := range []string{"", "?page=2", "?search=plugin-1", "?search=plugin-19&page=1"} {
		w := getResult(d, "/search/"+id+"/extensions"+q)
		require.Equal(t, http.StatusOK, w.Code)
	}
	assert.Equal(t, int64(1), st.downloads.Load())
}

// The page output is unchanged: filtering, paging and the single extension
// view still show the right extensions.
func TestResultReads_PageOutput(t *testing.T) {
	st := newCountingStorage(t, sampleResponse(30))
	d := newResultDeps(t, st, newFakeCache())
	id := uuid.NewString()

	w := getResult(d, "/search/"+id+"/extensions")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "plugin-0")
	assert.Contains(t, w.Body.String(), "plugin-24")
	assert.NotContains(t, w.Body.String(), "plugin-25")

	w = getResult(d, "/search/"+id+"/extensions?page=2")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "plugin-29")
	assert.NotContains(t, w.Body.String(), "plugin-24")

	w = getResult(d, "/search/"+id+"/extensions?search=Plugin%2017")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "plugin-17")
	assert.NotContains(t, w.Body.String(), "plugin-16")

	w = getResult(d, "/search/"+id+"/extension/plugin-5")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "plugin.php")

	w = getResult(d, "/search/"+id+"/extension/missing")
	assert.Equal(t, http.StatusNotFound, w.Code)

	w = getResult(d, "/search/"+id+"/export")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 31, strings.Count(w.Body.String(), "\n"))
}
