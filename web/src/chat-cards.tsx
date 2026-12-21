import { DatavizChart, type DatavizData, type DatavizType } from "@green-on-grey/ui-kit";

export interface DashboardCardPayload {
  visualizationId: string;
  title?: string;
  chartType?: string;
  spec?: Record<string, unknown>;
  data?: DatavizData | null;
  dataStatus?: string;
  lastError?: string | null;
  dashboardId?: string | null;
  dashboardTitle?: string | null;
  deleted?: boolean;
}

export interface DashboardCardProps {
  card: { cardId: string; payload: DashboardCardPayload };
  locale?: string;
}

/** FTR.NAB.DSH-0002 R4: visualization card rendered inside any Nabu web chat. */
export default function DashboardChatCard({ card }: DashboardCardProps) {
  const p = card.payload || {};
  if (p.deleted) {
    return <div className="pd-chatcard"><b>{p.title || p.visualizationId}</b><div className="muted small">Visualization deleted</div></div>;
  }
  return (
    <div className="pd-chatcard">
      <div className="pd-card-head"><b>{p.title || "Visualization"}</b>{p.dataStatus && p.dataStatus !== "ready" && <span className={`pd-badge ${p.dataStatus}`}>{p.dataStatus}</span>}</div>
      {p.dataStatus === "generating" ? (
        <div className="pd-placeholder">Generating data…</div>
      ) : p.data ? (
        <DatavizChart type={(p.chartType || "bar") as DatavizType} data={p.data} spec={p.spec} height={180} ariaLabel={p.title || "Visualization"} />
      ) : (
        <div className="pd-placeholder">{p.lastError || "No data"}</div>
      )}
      {p.dashboardTitle && <div className="muted small">On dashboard: {p.dashboardTitle}</div>}
    </div>
  );
}
