import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import type { i18n as I18n } from "i18next";
import { DatavizChart, Icon, type DatavizData, type DatavizType } from "@green-on-grey/ui-kit";
import en from "./locales/en.json";
import ru from "./locales/ru.json";
import de from "./locales/de.json";
import es from "./locales/es.json";
import zh from "./locales/zh.json";
import "./styles.css";

const pluginMessages: Record<string, unknown> = { en, ru, de, es, zh };

function installPluginMessages(i18n: I18n): void {
  for (const [lng, messages] of Object.entries(pluginMessages)) {
    i18n.addResourceBundle(lng, "translation", messages, true, true);
  }
}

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
  lastRefreshedAt?: string | null;
  finalized?: boolean;
  deleted?: boolean;
}

export interface DashboardCardProps {
  card: { cardId: string; payload: DashboardCardPayload };
  locale?: string;
  apiFetch?: (path: string, init?: RequestInit) => Promise<Response>;
}

const isFinalStatus = (s: string | undefined) => s === "ready" || s === "error" || s === "stale";

/** FTR.NAB.DSH-0002 R4: visualization card rendered inside any Nabu web chat.
 * The card polls only until the first final result and never refreshes later. */
export default function DashboardChatCard({ card, locale, apiFetch }: DashboardCardProps) {
  const { t, i18n } = useTranslation();
  installPluginMessages(i18n);
  const initial = card.payload || { visualizationId: card.cardId };
  const [p, setP] = useState<DashboardCardPayload>(initial);
  const [full, setFull] = useState(false);
  const propSig = [initial.visualizationId, initial.dataStatus, initial.lastRefreshedAt ?? "", initial.lastError ?? "", initial.deleted ? "1" : "0", initial.finalized ? "1" : "0"].join("|");
  useEffect(() => { setP(initial); /* eslint-disable-next-line react-hooks/exhaustive-deps */ }, [card.cardId, propSig]);

  const id = p.visualizationId || card.cardId;
  const generating = p.dataStatus === "generating" && !p.finalized;
  useEffect(() => {
    if (!id || !generating || !apiFetch) return;
    let cancelled = false;
    const started = Date.now();
    const tick = async () => {
      try {
        const res = await apiFetch(`/api/v1/plugins/dashboards/visualizations/${id}`);
        if (!res.ok || cancelled) return;
        const v = await res.json() as Partial<DashboardCardPayload> & { dataStatus?: string };
        if (cancelled) return;
        const status = v.dataStatus || "generating";
        setP((prev) => ({
          ...prev,
          visualizationId: id,
          title: v.title ?? prev.title,
          chartType: v.chartType ?? prev.chartType,
          spec: v.spec ?? prev.spec,
          data: v.data ?? prev.data,
          dataStatus: status,
          lastError: v.lastError ?? null,
          lastRefreshedAt: v.lastRefreshedAt ?? prev.lastRefreshedAt,
          dashboardId: v.dashboardId ?? prev.dashboardId,
          finalized: isFinalStatus(status),
        }));
      } catch { /* keep polling until timeout */ }
    };
    void tick();
    const timer = window.setInterval(() => {
      if (Date.now() - started > 5 * 60 * 1000) {
        window.clearInterval(timer);
        return;
      }
      void tick();
    }, 2000);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [id, generating, apiFetch]);

  if (p.deleted) {
    return <div className="pd-chatcard"><div className="pd-card-head"><div className="pd-card-title"><b>{p.title || p.visualizationId}</b></div></div><div className="pd-placeholder">{t("dsh.deleted")}</div></div>;
  }
  const data = p.data;
  const hasData = !!data && (
    !!data.labels?.length || !!data.series?.length || data.value !== undefined ||
    !!((data as { kpis?: unknown[] }).kpis?.length)
  );
  const time = p.lastRefreshedAt ? new Date(p.lastRefreshedAt).toLocaleString(locale || i18n.language) : null;
  const badge = p.dataStatus && p.dataStatus !== "ready" && p.dataStatus !== "generating"
    ? <span className={`pd-badge ${p.dataStatus}`}>{t(`dsh.status.${p.dataStatus}`, { defaultValue: p.dataStatus })}</span>
    : null;
  const actions = (
    <span className="pd-card-actions">
      {generating && <span className="pd-chatcard-busy" role="status" aria-label={t("dsh.loading")}><Icon name="refresh" size={15} className="pd-spin" /></span>}
      <button type="button" className="btn sm pd-iconbtn" aria-label={t("dsh.open")} title={t("dsh.open")} onClick={() => setFull(true)}>
        <Icon name="expand" size={15} />
      </button>
    </span>
  );
  const chart = hasData ? (
    <DatavizChart type={(p.chartType || "bar") as DatavizType} data={data} spec={p.spec} height={180} ariaLabel={p.title || "Visualization"} />
  ) : (
    <div className="pd-placeholder">{p.dataStatus === "generating" ? t("dsh.loading") : (p.lastError || t("dsh.noData"))}</div>
  );
  return (
    <div className="pd-chatcard">
      <div className="pd-card-head">
        <div className="pd-card-title">
          <b>{p.title || "Visualization"}</b>
          {time && <small className="pd-card-time">{time}</small>}
        </div>
        {badge}
        {actions}
      </div>
      <div className="pd-chart-wrap">{chart}</div>
      {p.dashboardTitle && <div className="muted small">{p.dashboardTitle}</div>}
      {full && (
        <div className="pd-modal-bg" role="dialog" aria-modal="true" onClick={() => setFull(false)}>
          <div className="pd-modal pd-modal-full" onClick={(e) => e.stopPropagation()}>
            <header className="pd-head">
              <div className="pd-card-title">
                <h2>{p.title || "Visualization"}</h2>
                {time && <small className="pd-card-time">{time}</small>}
              </div>
              <span style={{ flex: 1 }} />
              <button type="button" className="btn sm pd-iconbtn" aria-label={t("dsh.close")} title={t("dsh.close")} onClick={() => setFull(false)}>
                <Icon name="x" size={15} />
              </button>
            </header>
            <div className="pd-chart-wrap pd-chart-wrap-full">
              {hasData ? (
                <DatavizChart type={(p.chartType || "bar") as DatavizType} data={data} spec={p.spec}
                  height={Math.max(280, Math.round((typeof window !== "undefined" ? window.innerHeight : 800) * 0.58))} ariaLabel={p.title || "Visualization"} />
              ) : (
                <div className="pd-placeholder">{p.lastError || t("dsh.noData")}</div>
              )}
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
