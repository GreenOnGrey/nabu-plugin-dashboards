-- FTR.NAB.DSH-0002: earlier visualizations could store row-shaped data instead
-- of DatavizData; mark them stale so the user or the agent can regenerate them.
-- +goose Up
UPDATE visualizations
SET data_status = 'stale',
    last_error = 'data must match DatavizData: labels and series (or value for kpi); update the visualization to regenerate'
WHERE data_status = 'ready'
  AND (
    data IS NULL
    OR jsonb_typeof(data) <> 'object'
    OR (chart_type = 'kpi' AND NOT (data ? 'value'))
    OR (chart_type <> 'kpi' AND NOT (data ? 'labels' AND data ? 'series'))
  );

-- +goose Down
UPDATE visualizations
SET data_status = 'ready',
    last_error = NULL
WHERE data_status = 'stale'
  AND last_error = 'data must match DatavizData: labels and series (or value for kpi); update the visualization to regenerate';
