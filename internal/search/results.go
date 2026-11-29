package search

import (
	"context"
	"time"

	"golang.org/x/sync/singleflight"

	"veloria/internal/manager"
	searchmodel "veloria/internal/search/model"
	typespb "veloria/internal/types"
	"veloria/internal/web"
)

const (
	resultsCacheTTL = 10 * time.Minute
	resultsTimeout  = 30 * time.Second

	summaryOverhead = 96
)

// resultLoads shares one download and decode of a stored result between all
// requests for the same search that arrive while it is in progress.
var resultLoads singleflight.Group

// loadResults returns the decoded results of a completed search. The returned
// response may be shared with other requests and must not be modified.
func loadResults(ctx context.Context, d *web.Deps, searchID string) (*manager.SearchResponse, error) {
	key := "search_results:" + searchID
	if d.Cache != nil {
		if v, ok := d.Cache.Get(key); ok {
			return v.(*manager.SearchResponse), nil
		}
	}

	ch := resultLoads.DoChan(searchID, func() (any, error) {
		// Detached so that one caller going away does not fail the others
		// waiting on the same load.
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resultsTimeout)
		defer cancel()

		var protoResults typespb.SearchResponse
		if err := d.S3().DownloadResult(lctx, searchID, &protoResults); err != nil {
			return nil, err
		}
		results := searchmodel.SearchResponseFromProto(&protoResults)
		if d.Cache != nil {
			d.Cache.Set(key, results, resultsCacheTTL)
		}
		return results, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*manager.SearchResponse), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// extensionSummaries is the per-extension list shown on a search page. It is
// cached on its own because it stays small when the full result is too large
// for the cache.
type extensionSummaries []web.ExtensionResultSummary

func (s extensionSummaries) CacheSize() int64 {
	size := int64(summaryOverhead)
	for _, e := range s {
		size += int64(summaryOverhead + len(e.Slug) + len(e.Name) + len(e.Version))
	}
	return size
}

// loadSummaries returns the extension summaries of a completed search. The
// returned slice may be shared with other requests and must not be modified.
func loadSummaries(ctx context.Context, d *web.Deps, searchID string) (extensionSummaries, error) {
	key := "search_extensions:" + searchID
	if d.Cache != nil {
		if v, ok := d.Cache.Get(key); ok {
			return v.(extensionSummaries), nil
		}
	}

	results, err := loadResults(ctx, d, searchID)
	if err != nil {
		return nil, err
	}

	summaries := make(extensionSummaries, 0, len(results.Results))
	for _, result := range results.Results {
		summaries = append(summaries, web.ExtensionResultSummary{
			Slug:           result.Slug,
			Name:           result.Name,
			Version:        result.Version,
			ActiveInstalls: result.ActiveInstalls,
			TotalMatches:   result.TotalMatches,
		})
	}
	if d.Cache != nil {
		d.Cache.Set(key, summaries, resultsCacheTTL)
	}
	return summaries, nil
}
