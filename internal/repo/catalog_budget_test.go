package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"veloria/internal/client"
	"veloria/internal/config"
)

// fakeCatalog serves query_plugins and query_themes pages up to lastPage and
// empty pages after it, each reporting pages as the page count. Records carry
// no download link and no parseable last_updated, so scans skip them and the
// tests stay light on memory.
type fakeCatalog struct {
	perPage  int
	lastPage int
	pages    int
	delay    time.Duration
	requests atomic.Int64
}

func (f *fakeCatalog) RoundTrip(req *http.Request) (*http.Response, error) {
	f.requests.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}

	kind := "plugins"
	if strings.Contains(req.URL.Path, "/themes/") {
		kind = "themes"
	}
	page, _ := strconv.Atoi(req.URL.Query().Get("page"))

	var buf bytes.Buffer
	fmt.Fprintf(&buf, `{"info":{"page":%d,"pages":%d,"results":%d},%q:[`, page, f.pages, f.pages*f.perPage, kind)
	if page <= f.lastPage {
		for i := range f.perPage {
			if i > 0 {
				buf.WriteByte(',')
			}
			fmt.Fprintf(&buf, `{"slug":"s-%d-%d","last_updated":"never"}`, page, i)
		}
	}
	buf.WriteString(`]}`)
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(&buf),
		Request:    req,
	}, nil
}

// useFakeCatalog routes the shared API client to f for the rest of the test.
// The client is process-wide, so tests using it must not run in parallel.
func useFakeCatalog(t *testing.T, f *fakeCatalog) *APIClient {
	t.Helper()
	hc := client.GetAPI()
	orig := hc.Transport
	hc.Transport = f
	t.Cleanup(func() { hc.Transport = orig })
	api := NewAPIClient("", zap.NewNop(), ThrottleConfig{})
	t.Cleanup(api.Close)
	return api
}

// dryRunDB returns a database handle that builds queries without a server,
// so the discovery scans see no known slugs.
func dryRunDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=127.0.0.1 port=1 user=none dbname=none sslmode=disable"}), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
	})
	if err != nil {
		t.Fatalf("open dry-run db: %v", err)
	}
	return db
}

type catalogScan struct {
	name string
	run  func(api *APIClient, db *gorm.DB, l *zap.Logger) error
}

func catalogScans() []catalogScan {
	since := time.Now().Add(-time.Hour)
	cfg := &config.Config{}
	return []catalogScan{
		{"FetchPluginsSince", func(api *APIClient, _ *gorm.DB, l *zap.Logger) error {
			_, err := FetchPluginsSince(context.Background(), api, l, since)
			return err
		}},
		{"FetchThemesSince", func(api *APIClient, _ *gorm.DB, l *zap.Logger) error {
			_, err := FetchThemesSince(context.Background(), api, l, since)
			return err
		}},
		{"discoverNewPlugins", func(api *APIClient, db *gorm.DB, l *zap.Logger) error {
			_, err := NewPluginStore(context.Background(), db, cfg, l, nil, api, nil).discoverNewPlugins()
			return err
		}},
		{"discoverNewThemes", func(api *APIClient, db *gorm.DB, l *zap.Logger) error {
			_, err := NewThemeStore(context.Background(), db, cfg, l, nil, api, nil).discoverNewThemes()
			return err
		}},
	}
}

// An upstream that always reports another page must not keep the scan going
// past the page limit.
func TestCatalogScansStopAtPageLimit(t *testing.T) {
	db := dryRunDB(t)
	for _, scan := range catalogScans() {
		t.Run(scan.name, func(t *testing.T) {
			f := &fakeCatalog{perPage: 1, lastPage: maxCatalogPages + 50, pages: 1 << 30}
			api := useFakeCatalog(t, f)
			core, logs := observer.New(zapcore.WarnLevel)

			err := scan.run(api, db, zap.New(core))
			if !errors.Is(err, errCatalogLimit) {
				t.Errorf("expected catalog limit error, got %v", err)
			}
			if got := f.requests.Load(); got != maxCatalogPages {
				t.Errorf("expected %d requests, got %d", maxCatalogPages, got)
			}
			if n := logs.FilterMessage("Stopping catalog scan").Len(); n != 1 {
				t.Errorf("expected one stop warning, got %d", n)
			}
		})
	}
}

// Pages larger than the requested page size must not let a scan take in more
// records than the record limit.
func TestCatalogScansStopAtRecordLimit(t *testing.T) {
	db := dryRunDB(t)
	const perPage = 5000
	limitPage := maxCatalogRecords/perPage + 1
	for _, scan := range catalogScans() {
		t.Run(scan.name, func(t *testing.T) {
			f := &fakeCatalog{perPage: perPage, lastPage: limitPage + 10, pages: 1 << 30}
			api := useFakeCatalog(t, f)

			err := scan.run(api, db, zap.NewNop())
			if !errors.Is(err, errCatalogLimit) {
				t.Errorf("expected catalog limit error, got %v", err)
			}
			if got := f.requests.Load(); got != int64(limitPage) {
				t.Errorf("expected %d requests, got %d", limitPage, got)
			}
		})
	}
}

// A catalog that ends normally is still read to the end.
func TestCatalogScansReadNormalCatalog(t *testing.T) {
	db := dryRunDB(t)
	for _, scan := range catalogScans() {
		t.Run(scan.name, func(t *testing.T) {
			f := &fakeCatalog{perPage: 100, lastPage: 3, pages: 3}
			api := useFakeCatalog(t, f)

			if err := scan.run(api, db, zap.NewNop()); err != nil {
				t.Fatalf("scan failed: %v", err)
			}
			if got := f.requests.Load(); got != 3 {
				t.Errorf("expected 3 requests, got %d", got)
			}
		})
	}
}

// A slow upstream must not hold the updater past the scan's time limit.
func TestCatalogScansStopAtTimeLimit(t *testing.T) {
	orig := maxCatalogScanDuration
	maxCatalogScanDuration = 100 * time.Millisecond
	t.Cleanup(func() { maxCatalogScanDuration = orig })

	db := dryRunDB(t)
	const lastPage = 40
	for _, scan := range catalogScans() {
		t.Run(scan.name, func(t *testing.T) {
			f := &fakeCatalog{perPage: 1, lastPage: lastPage, pages: 1 << 30, delay: 15 * time.Millisecond}
			api := useFakeCatalog(t, f)

			err := scan.run(api, db, zap.NewNop())
			if !errors.Is(err, errCatalogLimit) {
				t.Errorf("expected catalog limit error, got %v", err)
			}
			if got := f.requests.Load(); got >= lastPage {
				t.Errorf("expected the scan to stop early, got %d requests", got)
			}
		})
	}
}

// Shutdown is passed through as is, not reported as a scan limit.
func TestCatalogBudgetPassesShutdownThrough(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := newCatalogBudget(zap.NewNop(), "plugins").beforePage(ctx, 1)
	if !errors.Is(err, context.Canceled) || errors.Is(err, errCatalogLimit) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}
