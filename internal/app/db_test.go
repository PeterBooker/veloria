package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/postgres"

	"veloria/internal/auth"
)

var errWriteFailed = errors.New("value too long for type character varying(500)")

// failingPool fails every statement, so GORM logs each one at its error level.
type failingPool struct{}

func (failingPool) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errWriteFailed
}

func (failingPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errWriteFailed
}

func (failingPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, errWriteFailed
}

func (failingPool) QueryRowContext(context.Context, string, ...any) *sql.Row {
	return nil
}

func TestOpenDBKeepsBoundValuesOutOfTelemetry(t *testing.T) {
	const (
		accessToken  = "SECRET-ACCESS-TOKEN"
		refreshToken = "SECRET-REFRESH-TOKEN"
	)

	for _, debug := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "db_debug"}[debug], func(t *testing.T) {
			spans := tracetest.NewInMemoryExporter()
			prev := otel.GetTracerProvider()
			otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans)))
			t.Cleanup(func() { otel.SetTracerProvider(prev) })

			core, logs := observer.New(zap.InfoLevel)
			db, err := openDB(postgres.New(postgres.Config{Conn: failingPool{}}), zap.New(core), debug)
			require.NoError(t, err)

			err = db.Create(&auth.OAuthIdentity{
				UserID:       uuid.New(),
				Provider:     "github",
				ProviderID:   "1",
				AccessToken:  accessToken,
				RefreshToken: refreshToken,
			}).Error
			require.Error(t, err)

			err = db.Model(&auth.OAuthIdentity{ID: uuid.New()}).Updates(map[string]any{
				"access_token":  accessToken,
				"refresh_token": refreshToken,
			}).Error
			require.Error(t, err)

			var statements []string
			for _, s := range spans.GetSpans() {
				for _, a := range s.Attributes {
					if a.Key == "db.query.text" {
						statements = append(statements, a.Value.AsString())
					}
				}
			}
			require.Len(t, statements, 2)

			var logged []string
			for _, e := range logs.All() {
				logged = append(logged, e.Message)
			}
			require.Len(t, logged, 2)

			for _, out := range append(statements, logged...) {
				require.Contains(t, out, "oauth_identities")
				require.False(t, strings.Contains(out, accessToken) || strings.Contains(out, refreshToken),
					"bound token value leaked: %s", out)
			}
		})
	}
}
