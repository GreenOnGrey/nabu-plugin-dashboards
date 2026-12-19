-- FTR.NAB.DSH-0001: the dashboards stub owns a database and a migration ledger.
-- +goose Up
CREATE TABLE dashboard_meta (
  id boolean PRIMARY KEY DEFAULT true CHECK (id),
  created_at timestamptz NOT NULL DEFAULT now(),
  schema_version int NOT NULL DEFAULT 1
);
INSERT INTO dashboard_meta (id) VALUES (true) ON CONFLICT DO NOTHING;

-- +goose Down
DROP TABLE dashboard_meta;
