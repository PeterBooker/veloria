-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_searches_public_created_at
    ON searches (created_at DESC, status)
    WHERE private = false;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_searches_public_created_at;
