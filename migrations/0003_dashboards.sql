-- FTR.NAB.DSH-0002: dashboards, standalone visualizations, sharing, runs and settings.
-- +goose Up
CREATE TABLE plugin_settings (
  key text PRIMARY KEY,
  value jsonb NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE dashboards (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  owner_id uuid NOT NULL,
  title text NOT NULL,
  model_connection_id uuid,
  model text,
  refresh_interval text NOT NULL DEFAULT '1d' CHECK (refresh_interval IN ('1h','1d','1w')),
  core_job_id uuid,
  refresh_run_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX dashboards_owner_idx ON dashboards (owner_id);

CREATE TABLE dashboard_shares (
  dashboard_id uuid PRIMARY KEY REFERENCES dashboards(id) ON DELETE CASCADE,
  group_id uuid NOT NULL,
  created_by uuid NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE visualizations (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  owner_id uuid NOT NULL,
  dashboard_id uuid REFERENCES dashboards(id) ON DELETE SET NULL,
  title text NOT NULL,
  chart_type text NOT NULL CHECK (chart_type IN ('bar','stacked_bar','line','area','pie','scatter','kpi')),
  spec jsonb NOT NULL DEFAULT '{}'::jsonb,
  data_contract jsonb NOT NULL,
  contract_version int NOT NULL DEFAULT 1,
  data_prompt text NOT NULL,
  prompt_version int NOT NULL DEFAULT 1,
  data jsonb,
  data_status text NOT NULL DEFAULT 'empty' CHECK (data_status IN ('empty','generating','ready','stale','error')),
  last_error text,
  layout_x int NOT NULL DEFAULT 0,
  layout_y int NOT NULL DEFAULT 0,
  layout_w int NOT NULL DEFAULT 6,
  layout_h int NOT NULL DEFAULT 4,
  last_refreshed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX visualizations_owner_idx ON visualizations (owner_id);
CREATE INDEX visualizations_dashboard_idx ON visualizations (dashboard_id);

CREATE TABLE dashboard_refresh_runs (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  dashboard_id uuid,
  visualization_id uuid,
  owner_id uuid NOT NULL,
  job_run_id uuid,
  kind text NOT NULL CHECK (kind IN ('dashboard_refresh','manual_dashboard','manual_visualization','generation')),
  attempt int NOT NULL DEFAULT 1,
  status text NOT NULL CHECK (status IN ('running','ok','failed','stale')),
  error_class text,
  error_text text,
  model text,
  connection_id uuid,
  tokens_in int NOT NULL DEFAULT 0,
  tokens_out int NOT NULL DEFAULT 0,
  cost_usd float8 NOT NULL DEFAULT 0,
  started_at timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz
);
CREATE INDEX dashboard_refresh_runs_owner_idx ON dashboard_refresh_runs (owner_id, started_at);
CREATE INDEX dashboard_refresh_runs_dashboard_idx ON dashboard_refresh_runs (dashboard_id, started_at);

CREATE TABLE dashboard_chats (
  user_id uuid NOT NULL,
  dashboard_id uuid NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
  conversation_id uuid NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, dashboard_id)
);

CREATE TABLE dashboard_messages (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL,
  dashboard_id uuid NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
  role text NOT NULL CHECK (role IN ('user','assistant')),
  text text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE dashboard_messages;
DROP TABLE dashboard_chats;
DROP TABLE dashboard_refresh_runs;
DROP TABLE visualizations;
DROP TABLE dashboard_shares;
DROP TABLE dashboards;
DROP TABLE plugin_settings;
