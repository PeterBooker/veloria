-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_searches_anonymous_created_at
    ON searches (created_at)
    WHERE user_id IS NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_searches_anonymous_created_at;
