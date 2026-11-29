package auth

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/markbates/goth"
	"github.com/markbates/goth/gothic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"veloria/internal/config"
)

const expiredSessionsDelete = "DELETE FROM http_sessions WHERE expires_on < now()"

type execRecord struct {
	query string
	args  []driver.Value
}

// recordingDB is a database/sql connector that accepts every Exec and records
// it, so pgstore can run against it without a database.
type recordingDB struct {
	mu    sync.Mutex
	execs []execRecord
}

func (d *recordingDB) Connect(context.Context) (driver.Conn, error) { return recordingConn{d}, nil }
func (d *recordingDB) Driver() driver.Driver                        { return recordingDriver{d} }

func (d *recordingDB) count(query string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, e := range d.execs {
		if e.query == query {
			n++
		}
	}
	return n
}

func (d *recordingDB) inserts() []execRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []execRecord
	for _, e := range d.execs {
		if strings.HasPrefix(e.query, "INSERT INTO http_sessions") {
			out = append(out, e)
		}
	}
	return out
}

type recordingDriver struct{ d *recordingDB }

func (r recordingDriver) Open(string) (driver.Conn, error) { return recordingConn(r), nil }

type recordingConn struct{ d *recordingDB }

func (recordingConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (recordingConn) Close() error                        { return nil }
func (recordingConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (c recordingConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	values := make([]driver.Value, len(args))
	for i, a := range args {
		values[i] = a.Value
	}
	c.d.mu.Lock()
	c.d.execs = append(c.d.execs, execRecord{query: query, args: values})
	c.d.mu.Unlock()
	return driver.RowsAffected(0), nil
}

func newRecordedSessionStore(t *testing.T) (*SessionStore, *recordingDB) {
	t.Helper()

	prevStore := gothic.Store
	t.Cleanup(func() { gothic.Store = prevStore })

	rec := &recordingDB{}
	ss, err := NewSessionStore(sql.OpenDB(rec), nil, &config.Config{
		SessionSecret: "test-secret-0123456789abcdef0123",
		Env:           "production",
	})
	require.NoError(t, err)
	return ss, rec
}

func TestSessionStoreDeletesExpiredSessions(t *testing.T) {
	prevInterval := sessionCleanupInterval
	sessionCleanupInterval = 10 * time.Millisecond
	t.Cleanup(func() { sessionCleanupInterval = prevInterval })

	ss, rec := newRecordedSessionStore(t)

	require.Eventually(t, func() bool { return rec.count(expiredSessionsDelete) > 0 },
		2*time.Second, 5*time.Millisecond, "expired http_sessions rows are never deleted")

	closed := make(chan struct{})
	go func() {
		ss.Close()
		ss.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return")
	}

	after := rec.count(expiredSessionsDelete)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, after, rec.count(expiredSessionsDelete), "cleanup kept running after Close")
}

// A cookieless GET /auth/{provider} stores a row for the pending flow. It must
// expire in minutes, not with the lifetime of a signed-in session.
func TestOAuthFlowSessionIsShortLived(t *testing.T) {
	ss, rec := newRecordedSessionStore(t)
	t.Cleanup(ss.Close)

	goth.UseProviders(NewAtlassianProvider(routeClientID, "dummy-secret", testOrigin+"/auth/atlassian/callback"))
	t.Cleanup(goth.ClearProviders)

	h := NewHandler(nil, ss, zap.NewNop())
	r := chi.NewRouter()
	r.Get("/auth/{provider}", h.BeginAuth)

	start := time.Now()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, testOrigin+"/auth/atlassian", nil))
	require.Equal(t, http.StatusTemporaryRedirect, w.Code)

	inserts := rec.inserts()
	require.Len(t, inserts, 1)
	expiresOn, ok := inserts[0].args[4].(time.Time)
	require.True(t, ok)
	assert.WithinRange(t, expiresOn, start, start.Add(10*time.Minute+time.Second),
		"pending OAuth flow row expires at %s", expiresOn)

	var flowCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == gothic.SessionName {
			flowCookie = c
		}
	}
	require.NotNil(t, flowCookie)
	assert.Positive(t, flowCookie.MaxAge)
	assert.LessOrEqual(t, flowCookie.MaxAge, 600)

	userSession, err := ss.store.New(httptest.NewRequest(http.MethodGet, "/", nil), sessionName)
	require.NoError(t, err)
	assert.Equal(t, 86400*7, userSession.Options.MaxAge, "signed-in sessions keep their lifetime")
}
