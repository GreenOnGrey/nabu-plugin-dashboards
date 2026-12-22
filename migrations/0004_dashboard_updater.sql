-- FTR.NAB.DSH-0002: scheduled refresh queue and dispatcher.
-- +goose Up
ALTER TABLE dashboards ADD COLUMN next_refresh_at timestamptz;
ALTER TABLE dashboards ADD COLUMN owner_timezone text NOT NULL DEFAULT 'UTC';

CREATE TABLE dashboard_refresh_jobs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  owner_id uuid NOT NULL,
  dashboard_id uuid REFERENCES dashboards(id) ON DELETE CASCADE,
  visualization_id uuid REFERENCES visualizations(id) ON DELETE CASCADE,
  kind text NOT NULL CHECK (kind IN ('dashboard','visualization')),
  due_at timestamptz NOT NULL DEFAULT now(),
  state text NOT NULL DEFAULT 'queued' CHECK (state IN ('queued','running','done','error')),
  core_run_id uuid,
  started_at timestamptz,
  finished_at timestamptz,
  error_text text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX dashboard_refresh_jobs_due_idx ON dashboard_refresh_jobs (state, due_at);
CREATE INDEX dashboard_refresh_jobs_dashboard_idx ON dashboard_refresh_jobs (dashboard_id, started_at);

-- +goose Down
DROP TABLE dashboard_refresh_jobs;
ALTER TABLE dashboards DROP COLUMN owner_timezone;
ALTER TABLE dashboards DROP COLUMN next_refresh_at;
