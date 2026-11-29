package repo

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// argsPool is a gorm.ConnPool that records the arguments of each statement
// and then fails it, so a test can see what would have been stored.
type argsPool struct {
	mu   sync.Mutex
	args [][]any
}

var errNoDatabase = errors.New("no database in this test")

func (p *argsPool) record(args []any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.args = append(p.args, args)
}

func (p *argsPool) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errNoDatabase
}

func (p *argsPool) ExecContext(_ context.Context, _ string, args ...any) (sql.Result, error) {
	p.record(args)
	return nil, errNoDatabase
}

func (p *argsPool) QueryContext(_ context.Context, _ string, args ...any) (*sql.Rows, error) {
	p.record(args)
	return nil, errNoDatabase
}

func (p *argsPool) QueryRowContext(_ context.Context, _ string, args ...any) *sql.Row {
	p.record(args)
	return &sql.Row{}
}

func TestRecordBoundsStoredErrorMessage(t *testing.T) {
	pool := &argsPool{}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	rec := NewIndexEventRecorder(db, zap.NewNop())

	// 3-byte runes, so the cut lands inside one unless it backs up.
	long := strings.Repeat("ü/€", 1<<20)
	rec.Record(IndexEvent{RepoType: "plugins", Slug: "evil", Status: IndexEventFailed, ErrorMessage: long})
	rec.Record(IndexEvent{RepoType: "plugins", Slug: "akismet", Status: IndexEventFailed, ErrorMessage: "download not found"})

	var stored []string
	for _, args := range pool.args {
		for _, a := range args {
			if s, ok := a.(string); ok && (strings.HasPrefix(s, "ü/€") || s == "download not found") {
				stored = append(stored, s)
			}
		}
	}
	require.Len(t, stored, 2, "both events should reach the insert")

	assert.LessOrEqual(t, len(stored[0]), maxIndexErrorMessageBytes)
	assert.Greater(t, len(stored[0]), maxIndexErrorMessageBytes-utf8.UTFMax)
	assert.True(t, utf8.ValidString(stored[0]), "truncation must not split a rune")
	assert.True(t, strings.HasPrefix(long, stored[0]), "the start of the message is kept")
	assert.Equal(t, "download not found", stored[1])
}
