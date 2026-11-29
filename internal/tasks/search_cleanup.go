package tasks

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	searchmodel "veloria/internal/search/model"
	"veloria/internal/storage"
)

const (
	// StuckSearchTimeout is how long a search can be in processing state before being marked as failed
	StuckSearchTimeout = 60 * time.Second
	// SearchCleanupInterval is how often to check for stuck searches
	SearchCleanupInterval = 30 * time.Second
	// SearchRetentionInterval is how often searches past their retention are
	// deleted. The scheduler first runs a job one interval after start-up, so
	// a daily interval would never run on a server restarted more often.
	SearchRetentionInterval = time.Hour

	searchRetentionBatch = 500
)

// CleanupStuckSearches marks searches that have been processing for too long as failed
func CleanupStuckSearches(db *gorm.DB, l *zap.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		cutoff := time.Now().Add(-StuckSearchTimeout)

		result := db.WithContext(ctx).
			Model(&searchmodel.Search{}).
			Where("status IN ? AND updated_at < ?", []string{searchmodel.StatusQueued, searchmodel.StatusProcessing}, cutoff).
			Update("status", searchmodel.StatusFailed)

		if result.Error != nil {
			l.Error("Failed to cleanup stuck searches", zap.Error(result.Error))
			return result.Error
		}

		if result.RowsAffected > 0 {
			l.Info("Marked stuck searches as failed", zap.Int64("count", result.RowsAffected))
		}

		return nil
	}
}

// DeleteExpiredSearches deletes searches with no owner that were created more
// than retentionDays days ago, together with their stored results. Searches
// that belong to a user are kept. Rows that reference a deleted search, such
// as reports, go with it through their foreign keys.
func DeleteExpiredSearches(db *gorm.DB, results func() storage.ResultStorage, retentionDays int, l *zap.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		store := results()
		if store == nil {
			return nil
		}

		cutoff := time.Now().AddDate(0, 0, -retentionDays)
		var deleted int64
		for {
			var ids []uuid.UUID
			err := db.WithContext(ctx).
				Model(&searchmodel.Search{}).
				Where("user_id IS NULL AND created_at < ?", cutoff).
				Order("created_at").
				Limit(searchRetentionBatch).
				Pluck("id", &ids).Error
			if err != nil {
				l.Error("Failed to list expired searches", zap.Error(err))
				return err
			}
			if len(ids) == 0 {
				break
			}

			// Results go first: a row left behind is found again on the next
			// run, an object whose row is gone would never be.
			for _, id := range ids {
				if err := store.DeleteResult(ctx, id.String()); err != nil {
					l.Error("Failed to delete expired search results", zap.String("search_id", id.String()), zap.Error(err))
					return err
				}
			}

			result := db.WithContext(ctx).Where("id IN ? AND user_id IS NULL", ids).Delete(&searchmodel.Search{})
			if result.Error != nil {
				l.Error("Failed to delete expired searches", zap.Error(result.Error))
				return result.Error
			}
			deleted += result.RowsAffected

			if len(ids) < searchRetentionBatch {
				break
			}
		}

		if deleted > 0 {
			l.Info("Deleted expired searches", zap.Int64("count", deleted), zap.Int("retention_days", retentionDays))
		}

		return nil
	}
}
