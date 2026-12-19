-- FTR.NAB.DSH-0001: lifecycle state, job history and the event ledger of the
-- dashboards stub. There is no dashboard content yet; the tables let the
-- plugin prove idempotent jobs and user data lifecycle before real data exists.
-- +goose Up
CREATE TABLE dashboard_user_state (
  user_id uuid PRIMARY KEY,
  archived_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE dashboard_job_runs (
  run_id uuid PRIMARY KEY,
  job_id uuid NOT NULL,
  user_id uuid,
  kind text NOT NULL,
  state text NOT NULL DEFAULT 'ok',
  finished_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE dashboard_events (
  event_id text PRIMARY KEY,
  type text NOT NULL,
  user_id uuid NOT NULL,
  received_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE dashboard_events;
DROP TABLE dashboard_job_runs;
DROP TABLE dashboard_user_state;
