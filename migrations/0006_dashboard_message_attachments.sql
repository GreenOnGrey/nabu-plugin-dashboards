-- FTR.NAB.DSH-0002: files attached to dashboard chat messages.
-- +goose Up
ALTER TABLE dashboard_messages ADD COLUMN attachments jsonb NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
ALTER TABLE dashboard_messages DROP COLUMN attachments;
