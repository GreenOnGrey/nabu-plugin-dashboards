-- FTR.NAB.DSH-0002: chat cards of visualizations and their one-time freeze.
-- +goose Up
CREATE TABLE IF NOT EXISTS dashboard_cards (
  visualization_id uuid NOT NULL,
  conversation_id uuid NOT NULL,
  core_message_id uuid NOT NULL,
  finalized_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (visualization_id, conversation_id)
);
CREATE INDEX IF NOT EXISTS dashboard_cards_visualization_idx ON dashboard_cards (visualization_id);

-- +goose Down
DROP TABLE IF EXISTS dashboard_cards;
