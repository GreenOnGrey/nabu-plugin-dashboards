-- FTR.NAB.DSH-0002: percent stacked bar and stacked area, plus the candlestick and waterfall types of dataviz.
-- +goose Up
ALTER TABLE visualizations DROP CONSTRAINT visualizations_chart_type_check;
ALTER TABLE visualizations ADD CONSTRAINT visualizations_chart_type_check
  CHECK (chart_type IN ('bar','stacked_bar','percent_stacked_bar','line','area','stacked_area','pie','scatter','kpi','candlestick','waterfall'));

-- +goose Down
ALTER TABLE visualizations DROP CONSTRAINT visualizations_chart_type_check;
ALTER TABLE visualizations ADD CONSTRAINT visualizations_chart_type_check
  CHECK (chart_type IN ('bar','stacked_bar','line','area','pie','scatter','kpi'));
