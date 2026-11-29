package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
)

// Catalog scans follow pagination metadata from the upstream API, so each scan
// is capped. The caps sit far above the real catalogs (about 60k plugins and
// 13k themes, 100 per page) and only stop an upstream that never ends.
const (
	maxCatalogPages   = 2000
	maxCatalogRecords = 200_000
)

// maxCatalogScanDuration is a variable so tests can shorten it.
var maxCatalogScanDuration = 2 * time.Hour

var errCatalogLimit = errors.New("catalog scan limit reached")

// withCatalogDeadline bounds a whole catalog scan, including requests in flight.
func withCatalogDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	cause := fmt.Errorf("%w: scan took longer than %s", errCatalogLimit, maxCatalogScanDuration)
	return context.WithTimeoutCause(ctx, maxCatalogScanDuration, cause)
}

// catalogBudget counts the pages and records of one catalog scan.
type catalogBudget struct {
	l       *zap.Logger
	kind    string
	records int
}

func newCatalogBudget(l *zap.Logger, kind string) *catalogBudget {
	return &catalogBudget{l: l, kind: kind}
}

// beforePage returns an error when the scan must stop before fetching page.
func (b *catalogBudget) beforePage(ctx context.Context, page int) error {
	if page > maxCatalogPages {
		return b.stop(page, fmt.Errorf("%w: more than %d pages", errCatalogLimit, maxCatalogPages))
	}
	if ctx.Err() != nil {
		cause := context.Cause(ctx)
		if errors.Is(cause, errCatalogLimit) {
			return b.stop(page, cause)
		}
		return cause
	}
	return nil
}

// fetchError returns err, or the scan deadline when that is what cut the
// request short.
func (b *catalogBudget) fetchError(ctx context.Context, page int, err error) error {
	if cause := context.Cause(ctx); errors.Is(cause, errCatalogLimit) {
		return b.stop(page, fmt.Errorf("%w: %w", cause, err))
	}
	return err
}

// addRecords counts the records of a fetched page and returns an error when
// the scan has received more than it may keep.
func (b *catalogBudget) addRecords(page, n int) error {
	b.records += n
	if b.records > maxCatalogRecords {
		return b.stop(page, fmt.Errorf("%w: more than %d records", errCatalogLimit, maxCatalogRecords))
	}
	return nil
}

func (b *catalogBudget) stop(page int, err error) error {
	b.l.Warn("Stopping catalog scan", zap.String("type", b.kind), zap.Int("page", page), zap.Int("records", b.records), zap.Error(err))
	return err
}
