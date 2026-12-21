import { useEffect, useRef } from "react";
import * as echarts from "echarts";

export interface ChartData {
  labels?: string[];
  series?: { name?: string; values?: (number | null)[]; color?: string }[];
  kpis?: { label?: string; value?: string | number; delta?: string }[];
  value?: string | number;
  delta?: string;
}

const PALETTE = ["#6D4AFF", "#12A876", "#C8333F", "#B87400", "#3AA0D8", "#8A5CF6"];

function buildOption(chartType: string, spec: Record<string, unknown>, data: ChartData) {
  const labels = Array.isArray(data.labels) ? data.labels : [];
  const series = Array.isArray(data.series) ? data.series : [];
  if (chartType === "pie") {
    const s = series[0];
    return {
      tooltip: { trigger: "item" },
      legend: { bottom: 0 },
      series: [{
        type: "pie",
        radius: ["38%", "68%"],
        data: labels.map((name, i) => ({ name, value: s?.values?.[i] ?? 0 })),
      }],
    };
  }
  const echartsType = chartType === "scatter" ? "scatter" : chartType === "line" || chartType === "area" ? "line" : "bar";
  return {
    color: PALETTE,
    tooltip: { trigger: "axis" },
    legend: { bottom: 0, type: "scroll" },
    grid: { left: 48, right: 24, top: 20, bottom: 48 },
    xAxis: chartType === "scatter"
      ? { type: "value", name: String(spec.xAxis ?? "") }
      : { type: "category", data: labels },
    yAxis: { type: "value", name: String(spec.yAxis ?? "") },
    series: series.map((s, i) => ({
      name: s.name || `Series ${i + 1}`,
      type: echartsType,
      data: s.values ?? [],
      smooth: echartsType === "line",
      stack: chartType === "stacked_bar" ? "total" : undefined,
      areaStyle: chartType === "area" ? { opacity: 0.25 } : undefined,
      symbolSize: chartType === "scatter" ? 10 : undefined,
      itemStyle: { color: s.color || PALETTE[i % PALETTE.length] },
      lineStyle: { width: 3, color: s.color || PALETTE[i % PALETTE.length] },
    })),
  };
}

/** FTR.NAB.DSH-0002: interactive ECharts view shared by dashboards, chat cards and admin stats. */
export function ChartView({ chartType, spec, data, height = 220, ariaLabel }: {
  chartType: string; spec?: Record<string, unknown>; data?: ChartData | null; height?: number; ariaLabel?: string;
}) {
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const el = box.current;
    if (!el || !data) return;
    const chart = echarts.init(el, undefined, { renderer: "svg" });
    chart.setOption(buildOption(chartType, spec ?? {}, data));
    const ro = typeof ResizeObserver !== "undefined" ? new ResizeObserver(() => chart.resize()) : null;
    ro?.observe(el);
    return () => { ro?.disconnect(); chart.dispose(); };
  }, [chartType, spec, data]);

  if (chartType === "kpi") {
    const value = data?.value ?? data?.kpis?.[0]?.value ?? "—";
    const delta = data?.delta ?? data?.kpis?.[0]?.delta;
    return (
      <div className="pd-kpi" aria-label={ariaLabel}>
        <b>{String(value)}</b>
        {delta && <span>{String(delta)}</span>}
      </div>
    );
  }
  if (!data) return null;
  return <div ref={box} className="pd-chart" style={{ height }} role="img" aria-label={ariaLabel ?? chartType} />;
}
