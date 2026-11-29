package report

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"veloria/internal/auth"
	"veloria/internal/config"
	"veloria/internal/service"
	"veloria/internal/user"
	"veloria/internal/web"
)

// reportDB is a database/sql driver that answers every search lookup with one
// search row of the given visibility and records the reasons of the reports
// inserted.
type reportDB struct {
	private bool

	mu      sync.Mutex
	reasons []string
}

func (d *reportDB) inserted() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.reasons...)
}

func (d *reportDB) Connect(context.Context) (driver.Conn, error) { return &reportConn{db: d}, nil }
func (d *reportDB) Driver() driver.Driver                        { return d }
func (d *reportDB) Open(string) (driver.Conn, error)             { return &reportConn{db: d}, nil }

type reportConn struct{ db *reportDB }

func (c *reportConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepared statements are not supported in this test")
}
func (c *reportConn) Close() error              { return nil }
func (c *reportConn) Begin() (driver.Tx, error) { return reportTx{}, nil }

func (c *reportConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.HasPrefix(query, `SELECT * FROM "searches"`):
		return &rowsOf{cols: []string{"id", "status", "private"}, vals: []driver.Value{args[0].Value, "completed", c.db.private}}, nil
	case strings.HasPrefix(query, `INSERT INTO "search_reports"`):
		cols := query[strings.Index(query, "(")+1 : strings.Index(query, ")")]
		for i, col := range strings.Split(cols, ",") {
			if strings.TrimSpace(col) == `"reason"` {
				c.db.mu.Lock()
				c.db.reasons = append(c.db.reasons, args[i].Value.(string))
				c.db.mu.Unlock()
			}
		}
		return &rowsOf{cols: []string{"id"}, vals: []driver.Value{uuid.NewString()}}, nil
	}
	return nil, errors.New("unexpected query in this test: " + query)
}

type reportTx struct{}

func (reportTx) Commit() error   { return nil }
func (reportTx) Rollback() error { return nil }

type rowsOf struct {
	cols []string
	vals []driver.Value
	done bool
}

func (r *rowsOf) Columns() []string { return r.cols }
func (r *rowsOf) Close() error      { return nil }
func (r *rowsOf) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.vals)
	return nil
}

func newReportHandler(t *testing.T, db *reportDB) http.Handler {
	t.Helper()
	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sql.OpenDB(db)}), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	reg := &service.Registry{}
	reg.SetDB(gdb, nil)

	r := chi.NewRouter()
	r.Post("/search/{uuid}/report", SubmitReport(web.NewDeps(reg, nil, &config.Config{})))
	return r
}

func postReport(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/search/"+uuid.NewString()+"/report", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reporter := &user.User{ID: uuid.New(), Name: "reporter"}
	req = req.WithContext(context.WithValue(req.Context(), auth.UserContextKey, reporter))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestSubmitReport_AcceptsPublicSearch(t *testing.T) {
	db := &reportDB{}
	h := newReportHandler(t, db)

	w := postReport(h, "")
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "Reported")

	longest := strings.Repeat("\U0001F600", maxReasonLength)
	w = postReport(h, url.Values{"reason": {"  " + longest + "  "}}.Encode())
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Equal(t, []string{"", longest}, db.inserted())
}

func TestSubmitReport_RejectsLongReason(t *testing.T) {
	db := &reportDB{}
	h := newReportHandler(t, db)

	w := postReport(h, url.Values{"reason": {strings.Repeat("a", maxReasonLength+1)}}.Encode())
	assert.Equal(t, http.StatusBadRequest, w.Code)

	w = postReport(h, "reason="+strings.Repeat("a", 1<<20-len("reason=")-1))
	assert.Equal(t, http.StatusBadRequest, w.Code)

	assert.Empty(t, db.inserted(), "a rejected report must not be stored")
}

func TestSubmitReport_RejectsPrivateSearch(t *testing.T) {
	db := &reportDB{private: true}
	h := newReportHandler(t, db)

	w := postReport(h, "reason=spam")
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Empty(t, db.inserted(), "a report on a private search must not be stored")
}
