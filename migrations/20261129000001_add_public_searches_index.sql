-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_searches_public_created_at
    ON searches (created_at DESC, status)
    WHERE private = false;

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_searches_user_created_at
    ON searches (user_id, created_at DESC);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_searches_user_created_at;
DROP INDEX CONCURRENTLY IF EXISTS idx_searches_public_created_at;
