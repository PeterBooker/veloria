-- +goose Up
-- +goose StatementBegin
CREATE INDEX idx_searches_anonymous_created_at ON searches(created_at) WHERE user_id IS NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_searches_anonymous_created_at;
-- +goose StatementEnd
