import { useCallback, useEffect, useRef, useState } from "react";
import type { i18n as I18n } from "i18next";
import { useTranslation } from "react-i18next";
import { Icon, Empty } from "@green-on-grey/ui-kit";
import { ChartView, type ChartData } from "./chart";
import en from "./locales/en.json";
import ru from "./locales/ru.json";
import de from "./locales/de.json";
import es from "./locales/es.json";
import zh from "./locales/zh.json";
import "./styles.css";

export interface PluginHostContext {
  pluginId: string;
  basePath: string;
  admin: boolean;
  locale: string;
  theme: string;
  user: { id: string; email: string; name: string; isAdmin: boolean };
  navigate: (path: string) => void;
  apiFetch: (path: string, init?: RequestInit) => Promise<Response>;
}

const pluginMessages: Record<string, unknown> = { en, ru, de, es, zh };

function installPluginMessages(i18n: I18n): void {
  for (const [lng, messages] of Object.entries(pluginMessages)) {
    i18n.addResourceBundle(lng, "translation", messages, true, true);
  }
}

interface ModelChoice { connectionId: string; model: string }
interface Share { id: string; title?: string }
interface Dashboard {
  id: string; title: string; ownerId: string; refreshInterval: "1h" | "1d" | "1w";
  model: ModelChoice | null; sharedWithGroup: Share | null; status: string; lastError?: string; updatedAt: string;
}
interface Visualization {
  id: string; title: string; chartType: string; dashboardId: string | null; dashboardTitle?: string | null;
  spec: Record<string, unknown>; layout: { x: number; y: number; w: number; h: number };
  data?: ChartData | null; dataStatus: string; lastError?: string | null; lastRefreshedAt?: string | null;
  updatedAt: string; dataContract?: Record<string, unknown> | null; dataPrompt?: string; contractVersion?: number; promptVersion?: number;
}
interface DashboardDetail {
  dashboard: Dashboard; visualizations: Visualization[];
  permissions: { canEdit: boolean; canRefresh: boolean; canManageSharing: boolean };
}
interface Settings {
  defaultModel: ModelChoice | null; availableIntervals: string[]; defaultInterval: string;
}
interface StatsItem {
  userId: string; email: string; dashboards: number; dashboardRuns: number; okRuns: number; failedRuns: number;
  chartGenerations: number; tokensIn: number; tokensOut: number; costRefreshUsd: number; costChatUsd: number; costUsd: number;
  lastRefreshAt?: string | null;
}
interface Stats {
  month: string; kpis: Record<string, number>;
  days: { day: string; costRefreshUsd: number; costChatUsd: number; tokensIn: number; tokensOut: number }[];
  items: StatsItem[];
}
interface ChatMessage { id: string; role: "user" | "assistant"; text: string; createdAt: string }

const API = "/api/v1/plugins/dashboards";
const ADMIN_API = "/admin/api/v1/plugins/dashboards";

async function call<T>(ctx: PluginHostContext, base: string, method: string, path: string, body?: unknown): Promise<T> {
  const res = await ctx.apiFetch(base + path, {
    method,
    headers: body !== undefined ? { "Content-Type": "application/json" } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  if (res.status === 204) return undefined as T;
  const data = await res.json().catch(() => undefined);
  if (!res.ok) {
    const err = (data as { error?: { code?: string; message?: string } } | undefined)?.error;
    throw new Error(err?.message || err?.code || `HTTP ${res.status}`);
  }
  return data as T;
}

function IconButton({ name, label, onClick, disabled }: { name: string; label: string; onClick: () => void; disabled?: boolean }) {
  return (
    <button type="button" className="btn sm pd-iconbtn" aria-label={label} title={label} onClick={onClick} disabled={disabled}>
      <Icon name={name as never} size={15} />
    </button>
  );
}

function statusLabel(t: (k: string) => string, status: string): string {
  if (status === "ok") return t("dsh.status.ok");
  if (status === "warning") return t("dsh.status.warning");
  if (status === "error") return t("dsh.status.error");
  if (status === "generating") return t("dsh.status.generating");
  if (status === "stale") return t("dsh.status.stale");
  if (status === "empty") return t("dsh.status.empty");
  return status;
}

function DataChart({ v, height = 220 }: { v: Visualization; height?: number }) {
  const { t } = useTranslation();
  if (v.dataStatus === "generating") return <div className="pd-placeholder">{t("dsh.generating")}</div>;
  if (!v.data && v.dataStatus !== "ready") {
    return <div className="pd-placeholder">{v.lastError || t("dsh.noData")}</div>;
  }
  if (v.dataStatus === "ready" && !v.data?.labels?.length && !v.data?.series?.length && v.data?.value === undefined && !v.data?.kpis?.length) {
    return <div className="pd-placeholder">{t("dsh.noData")}</div>;
  }
  return <ChartView chartType={v.chartType} spec={v.spec} data={v.data} height={height} ariaLabel={v.title} />;
}

function UserDashboards({ ctx }: { ctx: PluginHostContext }) {
  const { t } = useTranslation();
  const [list, setList] = useState<Dashboard[]>([]);
  const [selected, setSelected] = useState<string | null>(null);
  const [detail, setDetail] = useState<DashboardDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [full, setFull] = useState<Visualization | null>(null);
  const [chatOpen, setChatOpen] = useState(false);
  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [chatText, setChatText] = useState("");
  const [chatBusy, setChatBusy] = useState(false);
  const dragId = useRef<string | null>(null);

  const loadList = useCallback(async () => {
    try {
      const r = await call<{ items: Dashboard[] }>(ctx, API, "GET", "/dashboards");
      setList(r.items ?? []);
      setSelected((cur) => cur ?? r.items?.[0]?.id ?? null);
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setLoading(false);
    }
  }, [ctx]);

  const loadDetail = useCallback(async (id: string) => {
    try {
      const r = await call<DashboardDetail>(ctx, API, "GET", `/dashboards/${id}`);
      setDetail(r);
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, [ctx]);

  useEffect(() => { void loadList(); }, [loadList]);
  useEffect(() => { if (selected) void loadDetail(selected); else setDetail(null); }, [selected, loadDetail]);
  useEffect(() => {
    if (!selected) return;
    const timer = setInterval(() => { void loadDetail(selected); }, 4000);
    return () => clearInterval(timer);
  }, [selected, loadDetail]);
  useEffect(() => {
    if (!chatOpen || !selected) return;
    call<{ items: ChatMessage[] }>(ctx, API, "GET", `/chat/${selected}/messages`)
      .then((r) => setMessages(r.items ?? [])).catch(() => undefined);
  }, [chatOpen, selected, ctx]);

  const createDashboard = async () => {
    try {
      const d = await call<Dashboard>(ctx, API, "POST", "/dashboards", { title: t("dsh.newTitle") });
      await loadList();
      setSelected(d.id);
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
  };

  const refresh = async () => {
    if (!selected) return;
    try { await call(ctx, API, "POST", `/dashboards/${selected}/refresh`); await loadDetail(selected); }
    catch (e) { setError(e instanceof Error ? e.message : String(e)); }
  };

  const saveLayout = async (vizs: Visualization[]) => {
    if (!selected) return;
    try {
      await call(ctx, API, "PUT", `/dashboards/${selected}/layout`, {
        items: vizs.map((v) => ({ visualizationId: v.id, ...v.layout })),
      });
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
  };

  const onDrop = (target: Visualization) => {
    if (!detail || !dragId.current || dragId.current === target.id) return;
    const vizs = detail.visualizations.map((v) => ({ ...v, layout: { ...v.layout } }));
    const from = vizs.find((v) => v.id === dragId.current);
    const to = vizs.find((v) => v.id === target.id);
    dragId.current = null;
    if (!from || !to) return;
    [from.layout.x, from.layout.y, to.layout.x, to.layout.y] = [to.layout.x, to.layout.y, from.layout.x, from.layout.y];
    setDetail({ ...detail, visualizations: vizs });
    void saveLayout(vizs);
  };

  const startResize = (v: Visualization, e: React.PointerEvent) => {
    if (!detail) return;
    e.preventDefault();
    const startX = e.clientX, startY = e.clientY, sw = v.layout.w, sh = v.layout.h;
    const move = (ev: PointerEvent) => {
      const w = Math.min(12, Math.max(2, Math.round(sw + (ev.clientX - startX) / 70)));
      const h = Math.max(2, Math.round(sh + (ev.clientY - startY) / 60));
      setDetail((d) => d ? { ...d, visualizations: d.visualizations.map((x) => x.id === v.id ? { ...x, layout: { ...x.layout, w, h } } : x) } : d);
    };
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      setDetail((d) => {
        if (d) void saveLayout(d.visualizations);
        return d;
      });
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
  };

  const sendChat = async () => {
    if (!selected || !chatText.trim() || chatBusy) return;
    setChatBusy(true);
    try {
      await call(ctx, API, "POST", `/chat/${selected}/messages`, { text: chatText });
      setChatText("");
      const r = await call<{ items: ChatMessage[] }>(ctx, API, "GET", `/chat/${selected}/messages`);
      setMessages(r.items ?? []);
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
    finally { setChatBusy(false); }
  };

  if (loading) return <main className="page plugin-dashboards-page"><Empty icon="chart" title={t("dsh.title")}>{t("dsh.loading")}</Empty></main>;
  if (error && !list.length) return <main className="page plugin-dashboards-page"><Empty icon="alert" title={t("dsh.title")}>{error}</Empty></main>;

  return (
    <main className="page plugin-dashboards-page pd-layout">
      <aside className="pd-side">
        <div className="pd-side-head"><b>{t("dsh.dashboards")}</b></div>
        <button type="button" className="btn primary sm" onClick={() => void createDashboard()}>{t("dsh.new")}</button>
        <div className="pd-list">
          {list.map((d) => (
            <button key={d.id} type="button" className={`pd-item${selected === d.id ? " on" : ""}`} onClick={() => setSelected(d.id)}>
              <Icon name="chart" size={15} />
              <span><b>{d.title}</b><small>{d.sharedWithGroup ? t("dsh.shared") : statusLabel(t, d.status)}</small></span>
            </button>
          ))}
          {!list.length && <div className="muted small">{t("dsh.emptyList")}</div>}
        </div>
      </aside>

      <section className="pd-main">
        {!detail ? (
          <Empty icon="chart" title={t("dsh.title")}>{t("dsh.empty")}</Empty>
        ) : (
          <>
            <header className="pd-head">
              <h2>{detail.dashboard.title}</h2>
              <span className={`pd-badge ${detail.dashboard.status}`}>{statusLabel(t, detail.dashboard.status)}</span>
              <span style={{ flex: 1 }} />
              {detail.permissions.canRefresh && <IconButton name="refresh" label={t("dsh.refresh")} onClick={() => void refresh()} />}
              {detail.permissions.canEdit && <IconButton name="gear" label={t("dsh.settings")} onClick={() => setSettingsOpen(true)} />}
            </header>
            {detail.dashboard.lastError && (
              <div className="pd-banner error" role="alert">
                <span style={{ flex: 1 }}>{detail.permissions.canEdit ? detail.dashboard.lastError : t("dsh.staleViewer")}</span>
                {detail.permissions.canRefresh && <button type="button" className="btn sm" onClick={() => void refresh()}>{t("dsh.retry")}</button>}
              </div>
            )}
            <div className="pd-grid">
              {detail.visualizations.map((v) => (
                <article key={v.id} className="pd-card" style={{ gridColumn: `span ${Math.min(12, Math.max(1, v.layout?.w || 6))}` }}
                  draggable={detail.permissions.canEdit}
                  onDragStart={() => { dragId.current = v.id; }}
                  onDragOver={(e) => e.preventDefault()}
                  onDrop={() => onDrop(v)}>
                  <div className="pd-card-head">
                    <b>{v.title}</b>
                    {v.dataStatus !== "ready" && <span className={`pd-badge ${v.dataStatus}`}>{statusLabel(t, v.dataStatus)}</span>}
                  </div>
                  <DataChart v={v} />
                  <div className="pd-card-foot">
                    <small>{v.lastRefreshedAt ? new Date(v.lastRefreshedAt).toLocaleString(ctx.locale) : t("dsh.never")}</small>
                    <span className="pd-card-actions">
                      {detail.permissions.canEdit && <IconButton name="refresh" label={t("dsh.refresh")} onClick={() => void call(ctx, API, "POST", `/visualizations/${v.id}/refresh`).then(() => loadDetail(detail.dashboard.id)).catch((e) => setError(String(e)))} />}
                      <IconButton name="out" label={t("dsh.open")} onClick={() => setFull(v)} />
                    </span>
                  </div>
                  {detail.permissions.canEdit && <button type="button" className="pd-resize" aria-label={t("dsh.resize")} onPointerDown={(e) => startResize(v, e)} />}
                </article>
              ))}
              {!detail.visualizations.length && (
                <div className="pd-empty-grid">
                  <Empty icon="chart" title={t("dsh.noVisualizations")}>{t("dsh.noVisualizationsHint")}</Empty>
                </div>
              )}
            </div>
          </>
        )}
      </section>

      {detail && (
        <aside className={`pd-chat${chatOpen ? " open" : ""}`}>
          {!chatOpen ? (
            <button type="button" className="pd-chat-rail" onClick={() => setChatOpen(true)} aria-label={t("dsh.chat")} title={t("dsh.chat")}>
              <Icon name="msg" size={18} /><span>{t("dsh.chat")}</span>
            </button>
          ) : (
            <>
              <div className="pd-chat-head">
                <b>{t("dsh.chat")}</b>
                <span className="pd-context">{detail.dashboard.title}</span>
                <IconButton name="chevrons" label={t("dsh.collapse")} onClick={() => setChatOpen(false)} />
              </div>
              <div className="pd-msgs">
                {messages.map((m) => <div key={m.id} className={`pd-msg ${m.role}`}>{m.text}</div>)}
                {!messages.length && <div className="muted small">{t("dsh.chatEmpty")}</div>}
              </div>
              <form className="pd-chat-form" onSubmit={(e) => { e.preventDefault(); void sendChat(); }}>
                <input className="inp pd-chat-input" value={chatText} placeholder={t("dsh.chatPlaceholder")} onChange={(e) => setChatText(e.target.value)} />
                <button type="submit" className="btn primary sm" disabled={chatBusy}>{t("dsh.send")}</button>
              </form>
            </>
          )}
        </aside>
      )}

      {settingsOpen && detail && (
        <DashboardSettings ctx={ctx} detail={detail} onClose={() => setSettingsOpen(false)}
          onSaved={() => { setSettingsOpen(false); void loadList(); void loadDetail(detail.dashboard.id); }} />
      )}
      {full && (
        <div className="pd-modal-bg" role="dialog" aria-modal="true" onClick={() => setFull(null)}>
          <div className="pd-modal" onClick={(e) => e.stopPropagation()}>
            <header className="pd-head"><h2>{full.title}</h2><span style={{ flex: 1 }} /><IconButton name="x" label={t("dsh.close")} onClick={() => setFull(null)} /></header>
            <DataChart v={full} height={360} />
            {detail?.permissions.canEdit && (full.dataPrompt || full.dataContract) && (
              <details className="pd-details">
                <summary>{t("dsh.contract")}</summary>
                {full.dataPrompt && <pre>{full.dataPrompt}</pre>}
                {full.dataContract && <pre>{JSON.stringify(full.dataContract, null, 2)}</pre>}
              </details>
            )}
            {detail?.permissions.canEdit && (
              <div className="pd-modal-actions">
                <button type="button" className="btn sm" onClick={() => void call(ctx, API, "POST", `/visualizations/${full.id}/refresh`).then(() => { setFull(null); return loadDetail(detail.dashboard.id); }).catch((e) => setError(String(e)))}>{t("dsh.refresh")}</button>
                {full.dashboardId && <button type="button" className="btn sm" onClick={() => void call(ctx, API, "PUT", `/visualizations/${full.id}/dashboard`, { dashboardId: null }).then(() => { setFull(null); return loadDetail(detail.dashboard.id); }).catch((e) => setError(String(e)))}>{t("dsh.detach")}</button>}
                <button type="button" className="btn sm danger" onClick={() => void call(ctx, API, "DELETE", `/visualizations/${full.id}`).then(() => { setFull(null); return loadDetail(detail.dashboard.id); }).catch((e) => setError(String(e)))}>{t("dsh.delete")}</button>
              </div>
            )}
          </div>
        </div>
      )}
    </main>
  );
}

function DashboardSettings({ ctx, detail, onClose, onSaved }: { ctx: PluginHostContext; detail: DashboardDetail; onClose: () => void; onSaved: () => void }) {
  const { t } = useTranslation();
  const [settings, setSettings] = useState<Settings | null>(null);
  const [title, setTitle] = useState(detail.dashboard.title);
  const [interval, setIntervalValue] = useState(detail.dashboard.refreshInterval);
  const [connectionId, setConnectionId] = useState(detail.dashboard.model?.connectionId ?? "");
  const [model, setModel] = useState(detail.dashboard.model?.model ?? "");
  const [groupId, setGroupId] = useState(detail.dashboard.sharedWithGroup?.id ?? "");
  const [groups, setGroups] = useState<GroupOption[]>([]);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  useEffect(() => {
    call<Settings>(ctx, ADMIN_API, "GET", "/settings").then(setSettings).catch(() => {
      setSettings({ defaultModel: null, availableIntervals: ["1h", "1d", "1w"], defaultInterval: "1d" });
    });
    call<{ items: GroupOption[] }>(ctx, API, "GET", "/groups").then((r) => setGroups(r.items ?? [])).catch(() => undefined);
  }, [ctx]);

  const save = async () => {
    setBusy(true); setErr(null);
    try {
      const body: Record<string, unknown> = {
        title,
        refreshInterval: interval,
        model: connectionId.trim() && model.trim() ? { connectionId: connectionId.trim(), model: model.trim() } : null,
      };
      await call(ctx, API, "PATCH", `/dashboards/${detail.dashboard.id}`, body);
      await call(ctx, API, "PUT", `/dashboards/${detail.dashboard.id}/share`, { groupId: groupId.trim() || null });
      onSaved();
    } catch (e) { setErr(e instanceof Error ? e.message : String(e)); }
    finally { setBusy(false); }
  };

  return (
    <div className="pd-modal-bg" role="dialog" aria-modal="true" onClick={onClose}>
      <div className="pd-modal pd-settings" onClick={(e) => e.stopPropagation()}>
        <header className="pd-head"><h2>{t("dsh.settings")}</h2><span style={{ flex: 1 }} /><IconButton name="x" label={t("dsh.close")} onClick={onClose} /></header>
        {err && <div className="pd-banner error">{err}</div>}
        <label className="pd-field"><span>{t("dsh.name")}</span><input className="inp" value={title} onChange={(e) => setTitle(e.target.value)} /></label>
        <label className="pd-field"><span>{t("dsh.interval")}</span>
          <select className="sel" value={interval} onChange={(e) => setIntervalValue(e.target.value as "1h" | "1d" | "1w")}>
            {(settings?.availableIntervals ?? ["1h", "1d", "1w"]).map((iv) => <option key={iv} value={iv}>{t(`dsh.intervals.${iv}`)}</option>)}
          </select>
        </label>
        <label className="pd-field"><span>{t("dsh.model")}</span>
          <input className="inp" placeholder="connectionId" value={connectionId} onChange={(e) => setConnectionId(e.target.value)} />
          <input className="inp" placeholder="model" value={model} onChange={(e) => setModel(e.target.value)} />
          <small className="muted">{t("dsh.modelHint")}</small>
        </label>
        <label className="pd-field"><span>{t("dsh.share")}</span>
          {groups.length > 0 ? (
            <select className="sel" value={groupId} onChange={(e) => setGroupId(e.target.value)}>
              <option value="">{t("dsh.notShared")}</option>
              {groups.map((g) => <option key={g.id} value={g.id}>{g.title || g.id}</option>)}
            </select>
          ) : (
            <input className="inp" placeholder={t("dsh.groupPlaceholder")} value={groupId} onChange={(e) => setGroupId(e.target.value)} />
          )}
          <small className="muted">{t("dsh.shareHint")}</small>
        </label>
        <div className="pd-modal-actions">
          <button type="button" className="btn sm" onClick={onClose}>{t("dsh.cancel")}</button>
          <button type="button" className="btn primary sm" disabled={busy} onClick={() => void save()}>{t("dsh.save")}</button>
        </div>
      </div>
    </div>
  );
}

interface Connection { id: string; name: string; enabled?: boolean; models?: { id: string; name?: string }[] }
interface GroupOption { id: string; title?: string }

function AdminDashboards({ ctx }: { ctx: PluginHostContext }) {
  const { t } = useTranslation();
  const [tab, setTab] = useState<"settings" | "stats">("settings");
  const [settings, setSettings] = useState<Settings | null>(null);
  const [connections, setConnections] = useState<Connection[]>([]);
  const [stats, setStats] = useState<Stats | null>(null);
  const [month, setMonth] = useState(() => new Date().toISOString().slice(0, 7));
  const [err, setErr] = useState<string | null>(null);
  const [saved, setSaved] = useState(false);

  useEffect(() => {
    call<Settings>(ctx, ADMIN_API, "GET", "/settings").then(setSettings).catch((e) => setErr(String(e)));
    call<{ items: Connection[] }>(ctx, "/admin/api/v1", "GET", "/model-connections").then((r) => setConnections(r.items ?? [])).catch(() => undefined);
  }, [ctx]);
  useEffect(() => {
    if (tab !== "stats") return;
    call<Stats>(ctx, ADMIN_API, "GET", `/stats?month=${month}`).then(setStats).catch((e) => setErr(String(e)));
  }, [tab, month, ctx]);

  const save = async () => {
    if (!settings) return;
    setErr(null); setSaved(false);
    try {
      const r = await call<Settings>(ctx, ADMIN_API, "PATCH", "/settings", settings);
      setSettings(r); setSaved(true);
    } catch (e) { setErr(e instanceof Error ? e.message : String(e)); }
  };

  if (!settings) return <main className="page plugin-dashboards-page"><Empty icon="chart" title={t("dsh.adminTitle")}>{err || t("dsh.loading")}</Empty></main>;
  const modelOptions = connections.filter((c) => c.enabled !== false).flatMap((c) => (c.models ?? []).map((m) => ({ value: `${c.id}|${m.id}`, label: `${c.name} · ${m.name || m.id}` })));
  const modelValue = settings.defaultModel ? `${settings.defaultModel.connectionId}|${settings.defaultModel.model}` : "";
  const patchModel = (v: string) => {
    const [connectionId, model] = v.split("|");
    setSettings({ ...settings, defaultModel: v ? { connectionId, model } : null });
  };

  return (
    <main className="page plugin-dashboards-page">
      <h1>{t("dsh.adminTitle")}</h1>
      <div className="mtabs" role="tablist">
        <button type="button" role="tab" aria-selected={tab === "settings"} onClick={() => setTab("settings")}>{t("dsh.tabs.settings")}</button>
        <button type="button" role="tab" aria-selected={tab === "stats"} onClick={() => setTab("stats")}>{t("dsh.tabs.stats")}</button>
      </div>
      {err && <div className="pd-banner error">{err}</div>}
      {tab === "settings" && (
        <div className="pd-panel">
          <label className="pd-field"><span>{t("dsh.defaultModel")}</span>
            <select className="sel" value={modelValue} onChange={(e) => patchModel(e.target.value)}>
              <option value="">{t("dsh.noDefaultModel")}</option>
              {modelOptions.map((o) => <option key={o.value} value={o.value}>{o.label}</option>)}
            </select>
            {!modelOptions.length && <input className="inp" placeholder="connectionId|model" value={modelValue} onChange={(e) => patchModel(e.target.value)} />}
            <small className="muted">{t("dsh.defaultModelHint")}</small>
          </label>
          <div className="pd-field"><span>{t("dsh.availableIntervals")}</span>
            <div className="pd-row">
              {["1h", "1d", "1w"].map((iv) => {
                const on = settings.availableIntervals.includes(iv);
                return <label key={iv} className="pd-check"><input type="checkbox" checked={on} onChange={() => {
                  const next = on ? settings.availableIntervals.filter((x) => x !== iv) : [...settings.availableIntervals, iv];
                  if (!next.length) return;
                  setSettings({ ...settings, availableIntervals: next, defaultInterval: next.includes(settings.defaultInterval) ? settings.defaultInterval : next[0] });
                }} />{t(`dsh.intervals.${iv}`)}</label>;
              })}
            </div>
          </div>
          <label className="pd-field"><span>{t("dsh.defaultInterval")}</span>
            <select className="sel" value={settings.defaultInterval} onChange={(e) => setSettings({ ...settings, defaultInterval: e.target.value })}>
              {settings.availableIntervals.map((iv) => <option key={iv} value={iv}>{t(`dsh.intervals.${iv}`)}</option>)}
            </select>
            <small className="muted">{t("dsh.intervalHint")}</small>
          </label>
          <div className="pd-row">{saved && <span className="pd-badge ok">{t("dsh.saved")}</span>}<button type="button" className="btn primary sm" onClick={() => void save()}>{t("dsh.save")}</button></div>
        </div>
      )}
      {tab === "stats" && (
        <>
          <div className="pd-row" style={{ marginBottom: 12 }}>
            <label className="pd-row small">{t("dsh.month")} <input className="inp" type="month" value={month} max={new Date().toISOString().slice(0, 7)} onChange={(e) => setMonth(e.target.value || month)} /></label>
          </div>
          {!stats ? <Empty icon="chart" title={t("dsh.adminTitle")}>{t("dsh.loading")}</Empty> : (
            <>
              <div className="pd-kpis">
                <div><b>{stats.kpis.users ?? 0}</b><span>{t("dsh.kpi.users")}</span></div>
                <div><b>{stats.kpis.dashboards ?? 0}</b><span>{t("dsh.kpi.dashboards")}</span></div>
                <div><b>{stats.kpis.dashboardRuns ?? 0}</b><span>{t("dsh.kpi.runs")}</span></div>
                <div><b>{stats.kpis.chartGenerations ?? 0}</b><span>{t("dsh.kpi.generations")}</span></div>
                <div><b>${(stats.kpis.costUsd ?? 0).toFixed(2)}</b><span>{t("dsh.kpi.cost")}</span></div>
              </div>
              {stats.days.length > 0 && (
                <div className="pd-panel">
                  <h3>{t("dsh.chart.cost")}</h3>
                  <ChartView chartType="stacked_bar" spec={{ yAxis: "USD" }}
                    height={180} ariaLabel={t("dsh.chart.cost")}
                    data={{
                      labels: stats.days.map((d) => d.day.slice(8)),
                      series: [
                        { name: t("dsh.chart.refresh"), values: stats.days.map((d) => d.costRefreshUsd) },
                        { name: t("dsh.chart.chat"), values: stats.days.map((d) => d.costChatUsd) },
                      ],
                    }} />
                  <h3>{t("dsh.chart.tokens")}</h3>
                  <ChartView chartType="line" spec={{ yAxis: "tokens" }} height={180} ariaLabel={t("dsh.chart.tokens")}
                    data={{
                      labels: stats.days.map((d) => d.day.slice(8)),
                      series: [
                        { name: "in", values: stats.days.map((d) => d.tokensIn) },
                        { name: "out", values: stats.days.map((d) => d.tokensOut) },
                      ],
                    }} />
                </div>
              )}
              <table className="tbl">
                <thead><tr>
                  <th>{t("dsh.table.user")}</th><th>{t("dsh.table.dashboards")}</th><th>{t("dsh.table.runs")}</th>
                  <th>{t("dsh.table.generations")}</th><th>{t("dsh.table.tokens")}</th><th>{t("dsh.table.costRefresh")}</th>
                  <th>{t("dsh.table.costChat")}</th><th>{t("dsh.table.total")}</th><th>{t("dsh.table.last")}</th>
                </tr></thead>
                <tbody>
                  {stats.items.map((it) => (
                    <tr key={it.userId}>
                      <td><b>{it.email}</b></td><td>{it.dashboards}</td>
                      <td>{it.okRuns} / {it.failedRuns}</td><td>{it.chartGenerations}</td>
                      <td>{(it.tokensIn + it.tokensOut).toLocaleString()}</td>
                      <td>${it.costRefreshUsd.toFixed(2)}</td><td>${it.costChatUsd.toFixed(2)}</td>
                      <td><b>${it.costUsd.toFixed(2)}</b></td>
                      <td>{it.lastRefreshAt ? new Date(it.lastRefreshAt).toLocaleString(ctx.locale) : "—"}</td>
                    </tr>
                  ))}
                  {!stats.items.length && <tr><td colSpan={9} className="muted">{t("dsh.noStats")}</td></tr>}
                </tbody>
              </table>
            </>
          )}
        </>
      )}
    </main>
  );
}

export default function Routes(ctx: PluginHostContext) {
  const { i18n } = useTranslation();
  installPluginMessages(i18n);
  return ctx.admin ? <AdminDashboards ctx={ctx} /> : <UserDashboards ctx={ctx} />;
}
