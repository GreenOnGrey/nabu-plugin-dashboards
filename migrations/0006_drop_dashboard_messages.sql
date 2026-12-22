-- FTR.NAB.DSH-0002: the message history of the dashboard chat lives in
-- nabu-core; the plugin keeps only the binding to the hidden conversation.
-- +goose Up
DROP TABLE IF EXISTS dashboard_messages;

-- +goose Down
CREATE TABLE dashboard_messages (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL,
  dashboard_id uuid NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
  role text NOT NULL CHECK (role IN ('user','assistant')),
  text text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);
