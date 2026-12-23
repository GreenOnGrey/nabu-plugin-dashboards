import { useCallback, useEffect, useRef, useState } from "react";
import type { i18n as I18n } from "i18next";
import { useTranslation } from "react-i18next";
import { Icon, Empty, DatavizChart, DashboardGrid, Field, Select, type DatavizData, type DatavizType } from "@green-on-grey/ui-kit";
import { ChatLayout, ChatPanel, type ChatMessage as KitChatMessage, type ChatStep } from "@green-on-grey/ui-kit/chat";
import DashboardChatCard, { type DashboardCardPayload } from "./chat-cards";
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
  data?: DatavizData | null; dataStatus: string; lastError?: string | null; lastRefreshedAt?: string | null;
  updatedAt: string; dataContract?: Record<string, unknown> | null; dataPrompt?: string; contractVersion?: number; promptVersion?: number;
}
interface DashboardDetail {
  dashboard: Dashboard; visualizations: Visualization[];
  permissions: { canEdit: boolean; canRefresh: boolean; canManageSharing: boolean };
}
interface Settings {
  defaultModel: ModelChoice | null; availableIntervals: string[]; defaultInterval: string;
  thinkingOff: boolean; parallelDashboards: number; dashboardTimeoutMinutes: number;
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
interface ChatAttachmentInfo { id: string; fileName: string; mimeType?: string; size?: number }
interface ToolStepInfo {
  id: string; server?: string; tool?: string; summary?: string; status?: string;
  subagents?: { task: number; description: string; state: "running" | "done" | "failed" | "timeout" | "aborted"; tools: number; error?: string; result?: string }[];
}
interface ChatCardInfo { pluginId?: string; cardId: string; cardKey?: string; payload: DashboardCardPayload }
interface ChatMessage {
  id: string; role: "user" | "assistant" | "note" | "event"; text: string; createdAt: string;
  attachments?: ChatAttachmentInfo[]; voice?: boolean; status?: string; errorText?: string | null;
  replyTo?: string | null; queued?: boolean; toolSteps?: ToolStepInfo[]; card?: ChatCardInfo | null;
}

/** The live answer of the agent or a synthetic placeholder; a card is not an answer. */
export function hasLiveAssistant(messages: ChatMessage[]): boolean {
  return messages.some((m) => m.role === "assistant" && !m.card && (m.status === "pending" || m.status === "streaming"));
}

/** The final answer to a user message: only the assistant message replying to it, not a card. */
export function isFinalChatAnswer(m: ChatMessage, userMessageId: string): boolean {
  return m.role === "assistant" && !m.card && m.replyTo === userMessageId && m.status !== "pending" && m.status !== "streaming";
}

/** The progress steps of an answer as the kit draws them (FTR.NAB.DSH-0002 design R12). */
export function chatSteps(m: ChatMessage): ChatStep[] {
  return (m.toolSteps ?? []).map((s) => {
    const summary = s.summary ?? "";
    const rest = summary.includes(" — ") ? summary.slice(summary.indexOf(" — ") + 3) : (s.tool ?? summary);
    const status: ChatStep["status"] = s.status === "error" ? "error" : s.status === "running" ? "running" : "done";
    return {
      id: s.id, text: s.server ? `${s.server}: ${rest}` : rest, title: summary, status,
      subagents: s.subagents,
    };
  });
}

/** The visualization card attached to a message of the dashboard chat. */
export function chatCard(m: ChatMessage): ChatCardInfo | null {
  const c = m.card;
  return c && c.pluginId === "dashboards" && c.cardKey === "visualization" ? c : null;
}

/** History of the dashboard chat, oldest first. */
export function sortChatMessages(items: ChatMessage[]): ChatMessage[] {
  return [...items].sort((a, b) => a.createdAt.localeCompare(b.createdAt));
}
interface CoreConfig { voice?: boolean; voiceMaxSeconds?: number; uploadMaxBytes?: number }
interface AgentModel {
  connectionId: string; model: string; name: string; connection: string;
  caps: { image: boolean; reasoning: boolean; contextWindow: number };
  price?: { input: number; output: number; cacheRead: number; cacheWrite?: number };
}
interface AgentInfo {
  name: string; tone: string; model: AgentModel | null; defaultModel: AgentModel | null;
  chosen: boolean; availableModels: AgentModel[]; context?: { tokens: number; window: number };
}
const TONE_ICONS: Record<string, string> = { business: "tBusiness", friendly: "tFriendly", brief: "tBrief", mentor: "tMentor" };

const API = "/api/v1/plugins/dashboards";
const ADMIN_API = "/admin/api/v1/plugins/dashboards";
const CHAT_COLLAPSED_KEY = "nabu-dashboards-chat-collapsed";

function readChatCollapsed(): boolean {
  try { return typeof localStorage !== "undefined" && localStorage.getItem(CHAT_COLLAPSED_KEY) === "1"; } catch { return false; }
}
function writeChatCollapsed(v: boolean): void {
  try { localStorage.setItem(CHAT_COLLAPSED_KEY, v ? "1" : "0"); } catch { /* private mode */ }
}

async function call<T>(ctx: PluginHostContext, base: string, method: string, path: string, body?: unknown): Promise<T> {
  const form = body instanceof FormData;
  const res = await ctx.apiFetch(base + path, {
    method,
    headers: body !== undefined && !form ? { "Content-Type": "application/json" } : undefined,
    body: body === undefined ? undefined : form ? body : JSON.stringify(body),
  });
  if (res.status === 204) return undefined as T;
  const data = await res.json().catch(() => undefined);
  if (!res.ok) {
    const err = (data as { error?: { code?: string; message?: string } } | undefined)?.error;
    throw new Error(err?.message || err?.code || `HTTP ${res.status}`);
  }
  return data as T;
}

function IconButton({ name, label, onClick, disabled, active, busy, danger }: { name: string; label: string; onClick: () => void; disabled?: boolean; active?: boolean; busy?: boolean; danger?: boolean }) {
  return (
    <button type="button" className={`btn sm pd-iconbtn${active ? " on" : ""}${danger ? " pd-danger" : ""}`}
      aria-label={label} title={label} onClick={onClick} disabled={disabled}
      onPointerDown={(e) => { if (danger) e.stopPropagation(); }}
      onMouseDown={(e) => { if (danger) e.stopPropagation(); }}>
      <Icon name={name as never} size={15} className={busy ? "pd-spin" : ""} />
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

function DataChart({ v, height = 220, fill }: { v: Visualization; height?: number; fill?: boolean }) {
  const { t } = useTranslation();
  const data = v.data;
  // Old data stays on screen while a refresh is running; the refresh icon shows progress.
  const hasData = !!data && (
    !!data.labels?.length || !!data.series?.length || data.value !== undefined ||
    !!((data as { kpis?: unknown[] }).kpis?.length)
  );
  if (!hasData) {
    if (v.dataStatus === "generating") return <div className="pd-placeholder">{t("dsh.loading")}</div>;
    return <div className="pd-placeholder">{v.lastError || t("dsh.noData")}</div>;
  }
  return <DatavizChart type={v.chartType as DatavizType} spec={v.spec} data={data} height={height} fill={fill} ariaLabel={v.title} />;
}

function UserDashboards({ ctx }: { ctx: PluginHostContext }) {
  const { t } = useTranslation();
  const [list, setList] = useState<Dashboard[]>([]);
  const [selected, setSelected] = useState<string | null>(null);
  const [detail, setDetail] = useState<DashboardDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [editMode, setEditMode] = useState(false);
  const [sideOpen, setSideOpen] = useState(false);
  const [fullId, setFullId] = useState<string | null>(null);
  const [deleteViz, setDeleteViz] = useState<Visualization | null>(null);
  const [deleteBusy, setDeleteBusy] = useState(false);
  const [refreshingDashboard, setRefreshingDashboard] = useState<"idle" | "starting" | "running">("idle");
  const [busyCards, setBusyCards] = useState<Record<string, boolean>>({});
  const savingLayoutRef = useRef(false);
  const [chatCollapsed, setChatCollapsedState] = useState(readChatCollapsed);
  const [chatOpen, setChatOpen] = useState(false);
  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [chatBusy, setChatBusy] = useState(false);
  const [chatError, setChatError] = useState<string | null>(null);
  const [agent, setAgent] = useState<AgentInfo | null>(null);
  const [coreConfig, setCoreConfig] = useState<CoreConfig | null>(null);
  const [apiBase, setApiBase] = useState("");
  const uploadsRef = useRef<Record<string, ChatAttachmentInfo>>({});
  const selectedRef = useRef(selected);
  useEffect(() => { selectedRef.current = selected; }, [selected]);

  const setChatCollapsed = useCallback((v: boolean) => {
    setChatCollapsedState(v);
    writeChatCollapsed(v);
  }, []);

  const loadList = useCallback(async () => {
    try {
      const r = await call<{ items: Dashboard[] }>(ctx, API, "GET", "/dashboards");
      setList(r.items ?? []);
      setSelected((cur) => (cur && r.items?.some((d) => d.id === cur) ? cur : r.items?.[0]?.id ?? null));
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
      if (savingLayoutRef.current) return;
      setDetail((prev) => (prev && JSON.stringify(prev) === JSON.stringify(r) ? prev : r));
      setError(null);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  }, [ctx]);

  useEffect(() => { void loadList(); }, [loadList]);
  useEffect(() => { setEditMode(false); setFullId(null); setDeleteViz(null); setRefreshingDashboard("idle"); setBusyCards({}); if (selected) void loadDetail(selected); else setDetail(null); }, [selected, loadDetail]);
  useEffect(() => {
    if (!selected) return;
    const timer = setInterval(() => { void loadDetail(selected); }, 4000);
    return () => clearInterval(timer);
  }, [selected, loadDetail]);
  useEffect(() => {
    if (!selected) { setMessages([]); return; }
    let stopped = false;
    call<{ items: ChatMessage[] }>(ctx, API, "GET", `/chat/${selected}/messages?limit=100`)
      .then((r) => { if (!stopped) setMessages(sortChatMessages(r.items ?? [])); })
      .catch(() => undefined);
    return () => { stopped = true; };
  }, [selected, ctx]);
  const chatLive = hasLiveAssistant(messages) || messages.some((m) => m.role === "user" && m.queued);
  useEffect(() => {
    if (!selected || chatBusy || !chatLive) return;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const tick = async () => {
      try {
        const r = await call<{ items: ChatMessage[] }>(ctx, API, "GET", `/chat/${selected}/messages?limit=100`);
        if (stopped) return;
        const list = sortChatMessages(r.items ?? []);
        setMessages(list);
        if (!hasLiveAssistant(list) && !list.some((m) => m.role === "user" && m.queued)) return;
      } catch { /* keep polling */ }
      if (!stopped) timer = setTimeout(() => void tick(), 1500);
    };
    timer = setTimeout(() => void tick(), 1500);
    return () => { stopped = true; if (timer !== undefined) clearTimeout(timer); };
  }, [selected, ctx, chatBusy, chatLive]);
  useEffect(() => {
    call<AgentInfo>(ctx, "", "GET", "/api/v1/agent").then(setAgent).catch(() => undefined);
    call<CoreConfig>(ctx, "", "GET", "/api/v1/config").then(setCoreConfig).catch(() => undefined);
    fetch("/config.json", { cache: "no-store" }).then((r) => (r.ok ? r.json() : null))
      .then((cfg: { apiBaseUrl?: string } | null) => setApiBase((cfg?.apiBaseUrl ?? "").replace(/\/+$/, "")))
      .catch(() => undefined);
  }, [ctx]);

  const createDashboard = async () => {
    try {
      const d = await call<Dashboard>(ctx, API, "POST", "/dashboards", { title: t("dsh.newTitle") });
      await loadList();
      setSelected(d.id);
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
  };

  useEffect(() => {
    if (refreshingDashboard !== "running" || !detail) return;
    if (!detail.visualizations.some((v) => v.dataStatus === "generating")) setRefreshingDashboard("idle");
  }, [detail, refreshingDashboard]);

  const refresh = async () => {
    if (!selected || refreshingDashboard !== "idle") return;
    setRefreshingDashboard("starting");
    try {
      await call(ctx, API, "POST", `/dashboards/${selected}/refresh`);
      const r = await call<DashboardDetail>(ctx, API, "GET", `/dashboards/${selected}`);
      setDetail(r);
      setRefreshingDashboard(r.visualizations.some((v) => v.dataStatus === "generating") ? "running" : "idle");
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      setRefreshingDashboard("idle");
    }
  };

  const refreshVisualization = async (vizID: string) => {
    if (!selected || busyCards[vizID]) return;
    setBusyCards((prev) => ({ ...prev, [vizID]: true }));
    try {
      await call(ctx, API, "POST", `/visualizations/${vizID}/refresh`);
      await loadDetail(selected);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusyCards((prev) => {
        const next = { ...prev };
        delete next[vizID];
        return next;
      });
    }
  };

  const saveLayout = async (vizs: Visualization[]) => {
    if (!selected) return;
    try {
      await call(ctx, API, "PUT", `/dashboards/${selected}/layout`, {
        items: vizs.map((v) => ({ visualizationId: v.id, ...v.layout })),
      });
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
  };

  const saveLayoutItems = async (items: { id: string; x: number; y: number; w: number; h: number }[]) => {
    if (!selected || !detail) return;
    const byId = new Map(items.map((it) => [it.id, it]));
    const vizs = detail.visualizations.map((v) => {
      const it = byId.get(v.id);
      return it ? { ...v, layout: { x: it.x, y: it.y, w: it.w, h: it.h } } : v;
    });
    setDetail({ ...detail, visualizations: vizs });
    savingLayoutRef.current = true;
    try {
      await saveLayout(vizs);
    } finally {
      savingLayoutRef.current = false;
    }
  };

  const removeVisualization = async (vizID: string) => {
    if (!selected) return;
    setDeleteBusy(true);
    try {
      await call(ctx, API, "DELETE", `/visualizations/${vizID}`);
      await loadDetail(selected);
      setDeleteViz(null);
    } catch (e) { setError(e instanceof Error ? e.message : String(e)); }
    finally { setDeleteBusy(false); }
  };

  const patchAgent = useCallback(async (body: { name?: string; tone?: string; model?: { connectionId: string; model: string } | null }) => {
    try {
      setAgent((prev) => (prev ? { ...prev, ...(body.name ? { name: body.name } : {}), ...(body.tone ? { tone: body.tone } : {}) } : prev));
      const updated = await call<AgentInfo>(ctx, "", "PATCH", "/api/v1/agent", body);
      setAgent(updated);
      setChatError(null);
    } catch (e) {
      setChatError(e instanceof Error ? e.message : String(e));
    }
  }, [ctx]);

  const uploadFile = useCallback(async (file: File): Promise<{ id: string; fileName: string } | null> => {
    const form = new FormData();
    form.append("file", file);
    try {
      const data = await call<{ attachmentId: string }>(ctx, "", "POST", "/api/v1/attachments", form);
      const meta: ChatAttachmentInfo = { id: data.attachmentId, fileName: file.name, mimeType: file.type || undefined, size: file.size };
      uploadsRef.current[meta.id] = meta;
      return { id: meta.id, fileName: meta.fileName };
    } catch (e) {
      setChatError(e instanceof Error ? e.message : String(e));
      return null;
    }
  }, [ctx]);

  const transcribe = useCallback(async (recording: Blob): Promise<string> => {
    const form = new FormData();
    form.append("file", recording, "voice.webm");
    const data = await call<{ text?: string }>(ctx, "", "POST", "/api/v1/transcribe", form);
    return data.text ?? "";
  }, [ctx]);

  const loadAttachment = useCallback(async (a: { id: string }): Promise<Blob> => {
    const res = await ctx.apiFetch(`/api/v1/attachments/${a.id}`);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    return res.blob();
  }, [ctx]);

  const sendChat = (text: string, attachmentIds: string[] = [], voice = false): Promise<void> => {
    const trimmed = text.trim();
    const dashboardId = selected;
    const attachments = attachmentIds.map((id) => uploadsRef.current[id]).filter((a): a is ChatAttachmentInfo => Boolean(a));
    if (!dashboardId || (!trimmed && attachments.length === 0) || chatBusy || chatLive) return Promise.resolve();
    for (const id of attachmentIds) delete uploadsRef.current[id];
    const optimistic: ChatMessage = { id: `pending-${Date.now()}`, role: "user", text: trimmed, createdAt: new Date().toISOString(), attachments: attachments.length ? attachments : undefined, voice };
    setMessages((prev) => [...prev, optimistic]);
    setChatBusy(true);
    setChatError(null);
    void (async () => {
      try {
        const posted = await call<{ messageId?: string; message?: ChatMessage }>(ctx, API, "POST", `/chat/${dashboardId}/messages`, { text: trimmed, attachmentIds, voice });
        const userMessageId = posted.messageId ?? posted.message?.id ?? optimistic.id;
        const deadline = Date.now() + 3 * 60 * 1000;
        let latest: ChatMessage[] = [...messages, optimistic];
        let answer: ChatMessage | undefined;
        while (Date.now() < deadline) {
          await new Promise((resolve) => setTimeout(resolve, 1500));
          const r = await call<{ items: ChatMessage[] }>(ctx, API, "GET", `/chat/${dashboardId}/messages?limit=100`);
          latest = sortChatMessages(r.items ?? []);
          if (selectedRef.current === dashboardId) setMessages(latest);
          answer = latest.find((m) => isFinalChatAnswer(m, userMessageId));
          if (answer) break;
        }
        if (!answer && selectedRef.current === dashboardId) {
          setChatError(t("dsh.chatTimeout"));
        } else if (answer && selectedRef.current === dashboardId) {
          if (answer.status === "failed") setChatError(answer.errorText || t("dsh.chatError"));
          else setChatError(null);
        }
      } catch (e) {
        if (selectedRef.current === dashboardId) setChatError(e instanceof Error ? e.message : String(e));
      } finally {
        if (selectedRef.current === dashboardId) setChatBusy(false);
      }
    })();
    return Promise.resolve();
  };

  if (loading) return <div className="plugin-dashboards-page pd-full"><Empty icon="chart" title={t("dsh.title")}>{t("dsh.loading")}</Empty></div>;
  if (error && !list.length) return <div className="plugin-dashboards-page pd-full"><Empty icon="alert" title={t("dsh.title")}>{error}</Empty></div>;

  const full = fullId ? detail?.visualizations.find((v) => v.id === fullId) ?? null : null;

  const sideToggle = (
    <button type="button" className="iconbtn pd-side-btn" onClick={() => setSideOpen(true)} aria-label={t("dsh.dashboards")} title={t("dsh.dashboards")}>
      <Icon name="msg2" size={16} />
    </button>
  );

  return (
    <ChatLayout>
      <nav className={`nb-side${sideOpen ? " open" : ""}`} aria-label={t("dsh.dashboards")}>
        <button type="button" className="btn sm" style={{ width: "100%", justifyContent: "center" }} onClick={() => void createDashboard()}>
          <Icon name="plus" size={15} />{t("dsh.new")}
        </button>
        <div className="h">{t("dsh.dashboards")}</div>
        {list.map((d) => (
          <button key={d.id} type="button" className={`it${selected === d.id ? " on" : ""}`}
            onClick={() => { setSelected(d.id); setSideOpen(false); }} aria-current={selected === d.id}>
            <Icon name="chart" size={16} />
            <span className="nm">{d.title}</span>
            <span className="sub">{d.sharedWithGroup ? t("dsh.shared") : (d.lastError || d.status === "error" || d.status === "warning" || d.status === "stale") ? statusLabel(t, d.status) : t("dsh.personal")}</span>
          </button>
        ))}
        {!list.length && <div className="small muted" style={{ padding: "0 10px" }}>{t("dsh.emptyList")}</div>}
      </nav>
      {sideOpen && <button type="button" className="nb-scrim" aria-label={t("dsh.close")} onClick={() => setSideOpen(false)} />}

      <section className="pd-main">
        {!detail ? (
          <>
            <header className="pd-head">{sideToggle}</header>
            <Empty icon="chart" title={t("dsh.title")}>{t("dsh.empty")}</Empty>
          </>
        ) : (
          <>
            <header className="pd-head">
              {sideToggle}
              <h2>{detail.dashboard.title}</h2>
              {detail.dashboard.status && detail.dashboard.status !== "generating" && (
                <span className={`pd-badge ${detail.dashboard.status}`}>{statusLabel(t, detail.dashboard.status)}</span>
              )}
              <span style={{ flex: 1 }} />
              {detail.permissions.canRefresh && <IconButton name="refresh" label={t("dsh.refresh")} busy={refreshingDashboard !== "idle"} disabled={refreshingDashboard !== "idle"} onClick={() => void refresh()} />}
              {detail.permissions.canEdit && <IconButton name="gear" label={t("dsh.settings")} onClick={() => setSettingsOpen(true)} />}
              {detail.permissions.canEdit && (
                <IconButton name="edit" label={editMode ? t("dsh.editDone") : t("dsh.edit")}
                  active={editMode} onClick={() => setEditMode((v) => !v)} />
              )}
            </header>
            {detail.dashboard.lastError && (
              <div className="pd-banner error" role="alert">
                <span style={{ flex: 1 }}>{detail.permissions.canEdit ? detail.dashboard.lastError : t("dsh.staleViewer")}</span>
                {detail.permissions.canRefresh && <button type="button" className="btn sm" onClick={() => void refresh()}>{t("dsh.retry")}</button>}
              </div>
            )}
            {detail.visualizations.length ? (
              <div className={editMode ? "pd-grid-edit" : undefined}>
                <DashboardGrid
                  items={detail.visualizations.map((v) => ({ id: v.id, ...v.layout }))}
                  readOnly={!detail.permissions.canEdit || !editMode}
                  onChange={(items: { id: string; x: number; y: number; w: number; h: number }[]) => void saveLayoutItems(items)}
                >
                  {(item: { id: string; x: number; y: number; w: number; h: number }) => {
                    const v = detail.visualizations.find((x) => x.id === item.id)!;
                    const busy = v.dataStatus === "generating" || !!busyCards[v.id];
                    return (
                      <article className="pd-card">
                        <div className="pd-card-head">
                          <div className="pd-card-title">
                            <b>{v.title}</b>
                            <small className="pd-card-time">{v.lastRefreshedAt ? new Date(v.lastRefreshedAt).toLocaleString(ctx.locale) : t("dsh.never")}</small>
                          </div>
                          {v.dataStatus !== "ready" && v.dataStatus !== "generating" && <span className={`pd-badge ${v.dataStatus}`}>{statusLabel(t, v.dataStatus)}</span>}
                          <span className="pd-card-actions">
                            {detail.permissions.canEdit && <IconButton name="refresh" label={t("dsh.refresh")} busy={busy} disabled={busy} onClick={() => void refreshVisualization(v.id)} />}
                            <IconButton name="expand" label={t("dsh.open")} onClick={() => setFullId(v.id)} />
                            {editMode && detail.permissions.canEdit && (
                              <IconButton name="trash" label={t("dsh.delete")} danger onClick={() => setDeleteViz(v)} />
                            )}
                          </span>
                        </div>
                        <div className="pd-chart-wrap">
                          <DataChart v={v} fill />
                        </div>
                      </article>
                    );
                  }}
                </DashboardGrid>
              </div>
            ) : (
              <div className="pd-empty-grid">
                <Empty icon="chart" title={t("dsh.noVisualizations")}>{t("dsh.noVisualizationsHint")}</Empty>
              </div>
            )}
          </>
        )}
      </section>

      {deleteViz && (
        <div className="pd-modal-bg" role="dialog" aria-modal="true" onClick={() => { if (!deleteBusy) setDeleteViz(null); }}>
          <div className="pd-modal pd-delete-modal" onClick={(e) => e.stopPropagation()}>
            <header className="pd-head">
              <h2>{t("dsh.deleteVisualization")}</h2>
            </header>
            <p className="small">{t("dsh.deleteVisualizationConfirm", { title: deleteViz.title })}</p>
            <div className="pd-modal-actions">
              <button type="button" className="btn sm" disabled={deleteBusy} onClick={() => setDeleteViz(null)}>{t("dsh.cancel")}</button>
              <button type="button" className="btn danger-fill sm" disabled={deleteBusy} onClick={() => void removeVisualization(deleteViz.id)}>{t("dsh.delete")}</button>
            </div>
          </div>
        </div>
      )}

      {detail && (
        <ChatPanel
          key={selected ?? "dashboard"}
          id="dashboard-chat-panel"
          label={t("dsh.chat")}
          agent={agent ? {
            name: agent.name, icon: (TONE_ICONS[agent.tone] ?? "tBusiness") as never,
            model: agent.model ? { name: agent.model.name, connection: agent.model.connection } : null,
            title: t(`tones.${agent.tone}`, { defaultValue: agent.tone }),
          } : null}
          agentMenu={agent ? {
            options: Object.keys(TONE_ICONS).map((tone) => ({ key: tone, label: t(`tones.${tone}`, { defaultValue: tone }), icon: TONE_ICONS[tone] as never })),
            value: agent.tone,
            models: { available: agent.availableModels ?? [], model: agent.model, defaultModel: agent.defaultModel ?? null, chosen: !!agent.chosen, contextTokens: agent.context?.tokens ?? 0 },
            onRename: (name) => void patchAgent({ name }), onPick: (tone) => void patchAgent({ tone }), onModel: (model) => void patchAgent({ model }),
          } : undefined}
          context={detail.dashboard.title}
          contextTitle={detail.dashboard.title}
          collapsed={chatCollapsed}
          onCollapse={() => setChatCollapsed(true)}
          onExpand={() => setChatCollapsed(false)}
          open={chatOpen}
          onClose={() => setChatOpen(false)}
          fabLabel={agent?.name ?? t("dsh.chat")}
          onFab={() => setChatOpen(true)}
          chat={{
            agentName: agent?.name ?? t("dsh.chat"),
            messages: [
              ...messages.map((m): KitChatMessage => {
                const card = chatCard(m);
                return {
                  id: m.id, role: m.role, text: card ? "" : m.text, createdAt: m.createdAt,
                  status: (m.status as KitChatMessage["status"]) ?? "done",
                  queued: m.queued,
                  steps: chatSteps(m),
                  content: card ? <DashboardChatCard card={card} locale={ctx.locale} apiFetch={ctx.apiFetch} /> : undefined,
                  attachments: m.attachments?.map((a) => ({
                    id: a.id, fileName: a.fileName, mimeType: a.mimeType, size: a.size,
                    href: `${apiBase}/api/v1/attachments/${a.id}`,
                  })),
                };
              }),
              ...((chatBusy || chatLive) && !hasLiveAssistant(messages) ? [{ id: "pending-assistant", role: "assistant" as const, text: "", createdAt: "1970-01-01T00:00:00.000Z", status: "streaming" as const }] : []),
            ],
            busy: chatBusy || chatLive,
            historyError: chatError,
            emptyHint: t("dsh.chatEmpty"),
            upload: coreConfig?.uploadMaxBytes ? { maxBytes: coreConfig.uploadMaxBytes } : undefined,
            onUpload: uploadFile,
            onTranscribe: coreConfig?.voice ? transcribe : undefined,
            voiceMaxSeconds: coreConfig?.voiceMaxSeconds ?? 300,
            loadAttachment,
            onSend: (text, attachmentIds, voice) => sendChat(text, attachmentIds, voice),
          }}
        />
      )}

      {settingsOpen && detail && (
        <DashboardSettings ctx={ctx} detail={detail} onClose={() => setSettingsOpen(false)}
          onSaved={() => { setSettingsOpen(false); void loadList(); void loadDetail(detail.dashboard.id); }}
          onDeleted={() => { setSettingsOpen(false); setDetail(null); setSelected(null); void loadList(); }} />
      )}
      {full && (
        <div className="pd-modal-bg" role="dialog" aria-modal="true" onClick={() => setFullId(null)}>
          <div className="pd-modal pd-modal-full" onClick={(e) => e.stopPropagation()}>
            <header className="pd-head">
              <div className="pd-card-title">
                <h2>{full.title}</h2>
                <small className="pd-card-time">{full.lastRefreshedAt ? new Date(full.lastRefreshedAt).toLocaleString(ctx.locale) : t("dsh.never")}</small>
              </div>
              <IconButton name="x" label={t("dsh.close")} onClick={() => setFullId(null)} />
            </header>
            <div className="pd-chart-wrap pd-chart-wrap-full">
              <DataChart v={full} fill height={Math.max(280, Math.round((typeof window !== "undefined" ? window.innerHeight : 800) * 0.58))} />
            </div>
            {detail?.permissions.canEdit && (full.dataPrompt || full.dataContract) && (
              <details className="pd-details">
                <summary>{t("dsh.contract")}</summary>
                {full.dataPrompt && <pre>{full.dataPrompt}</pre>}
                {full.dataContract && <pre>{JSON.stringify(full.dataContract, null, 2)}</pre>}
              </details>
            )}
          </div>
        </div>
      )}
    </ChatLayout>
  );
}

function DashboardSettings({ ctx, detail, onClose, onSaved, onDeleted }: {
  ctx: PluginHostContext; detail: DashboardDetail; onClose: () => void; onSaved: () => void; onDeleted: () => void;
}) {
  const { t } = useTranslation();
  const [settings, setSettings] = useState<Settings | null>(null);
  const [title, setTitle] = useState(detail.dashboard.title);
  const [interval, setIntervalValue] = useState(detail.dashboard.refreshInterval);
  const [groupId, setGroupId] = useState(detail.dashboard.sharedWithGroup?.id ?? "");
  const [groups, setGroups] = useState<GroupOption[]>([]);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);

  useEffect(() => {
    call<Settings>(ctx, ADMIN_API, "GET", "/settings").then(setSettings).catch(() => {
      setSettings({ defaultModel: null, availableIntervals: ["1h", "1d", "1w"], defaultInterval: "1d", thinkingOff: false, parallelDashboards: 10, dashboardTimeoutMinutes: 5 });
    });
    call<{ items: GroupOption[] }>(ctx, API, "GET", "/groups").then((r) => setGroups(r.items ?? [])).catch(() => undefined);
  }, [ctx]);

  const save = async () => {
    setBusy(true); setErr(null);
    try {
      const body: Record<string, unknown> = { title, refreshInterval: interval };
      await call(ctx, API, "PATCH", `/dashboards/${detail.dashboard.id}`, body);
      await call(ctx, API, "PUT", `/dashboards/${detail.dashboard.id}/share`, { groupId: groupId.trim() || null });
      onSaved();
    } catch (e) { setErr(e instanceof Error ? e.message : String(e)); }
    finally { setBusy(false); }
  };

  const remove = async () => {
    setBusy(true); setErr(null);
    try {
      await call(ctx, API, "DELETE", `/dashboards/${detail.dashboard.id}`);
      onDeleted();
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
      setBusy(false);
    }
  };

  return (
    <>
      <div className="pd-modal-bg" role="dialog" aria-modal="true" onClick={onClose}>
        <div className="pd-modal pd-settings" onClick={(e) => e.stopPropagation()}>
        <header className="pd-head"><h2>{t("dsh.settings")}</h2><span style={{ flex: 1 }} /><IconButton name="x" label={t("dsh.close")} onClick={onClose} /></header>
        {err && <div className="pd-banner error">{err}</div>}
        <Field label={t("dsh.name")} htmlFor="dsh-name" flush><input id="dsh-name" className="inp" value={title} onChange={(e) => setTitle(e.target.value)} /></Field>
        <Field label={t("dsh.interval")} htmlFor="dsh-interval" flush>
          <Select id="dsh-interval" className="pd-select" value={interval} label={t("dsh.interval")}
            onChange={(v) => setIntervalValue(v as "1h" | "1d" | "1w")}
            options={(settings?.availableIntervals ?? ["1h", "1d", "1w"]).map((iv) => ({ value: iv, label: t(`dsh.intervals.${iv}`) }))} />
        </Field>
        <Field label={t("dsh.share")} htmlFor="dsh-share" hint={t("dsh.shareHint")} flush>
          <Select id="dsh-share" className="pd-select" value={groupId} label={t("dsh.share")} onChange={setGroupId}
            options={[{ value: "", label: t("dsh.notShared") }, ...groups.map((g) => ({ value: g.id, label: g.title || g.id }))]} />
        </Field>
        <div className="pd-settings-actions">
          <button type="button" className="btn danger sm pd-delete-btn" disabled={busy} onClick={() => setConfirmDelete(true)}>{t("dsh.delete")}</button>
          <span className="pd-grow" />
          <button type="button" className="btn sm" onClick={onClose}>{t("dsh.cancel")}</button>
          <button type="button" className="btn primary sm" disabled={busy} onClick={() => void save()}>{t("dsh.save")}</button>
        </div>
        </div>
      </div>
      {confirmDelete && (
        <div className="pd-modal-bg pd-confirm-layer" role="dialog" aria-modal="true"
          onClick={() => { if (!busy) setConfirmDelete(false); }}>
          <div className="pd-modal pd-delete-modal" onClick={(e) => e.stopPropagation()}>
            <header className="pd-head">
              <h2>{t("dsh.deleteDashboard")}</h2>
            </header>
            <p className="small">{t("dsh.deleteConfirm")}</p>
            <div className="pd-modal-actions">
              <button type="button" className="btn sm" disabled={busy} onClick={() => setConfirmDelete(false)}>{t("dsh.cancel")}</button>
              <button type="button" className="btn danger-fill sm" disabled={busy} onClick={() => void remove()}>{t("dsh.delete")}</button>
            </div>
          </div>
        </div>
      )}
    </>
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

  if (!settings) return <div className="plugin-dashboards-page"><Empty icon="chart" title={t("dsh.adminTitle")}>{err || t("dsh.loading")}</Empty></div>;
  const lng = ctx.locale;
  const n = (v: number) => new Intl.NumberFormat(lng).format(v);
  const usd = (v: number) => new Intl.NumberFormat(lng, { style: "currency", currency: "USD", maximumFractionDigits: 2 }).format(v);
  const modelOptions = connections.filter((c) => c.enabled !== false).flatMap((c) => (c.models ?? []).map((m) => ({ value: `${c.id}|${m.id}`, label: `${c.name} · ${m.name || m.id}` })));
  const modelValue = settings.defaultModel ? `${settings.defaultModel.connectionId}|${settings.defaultModel.model}` : "";
  const patchModel = (v: string) => {
    const [connectionId, model] = v.split("|");
    setSettings({ ...settings, defaultModel: v ? { connectionId, model } : null });
  };

  return (
    <>
      <h2 style={{ margin: 0 }}>{t("dsh.adminTitle")}</h2>
      <p className="lead">{t("dsh.adminLead")}</p>
      <div className="mtabs" role="tablist">
        <button type="button" role="tab" aria-selected={tab === "settings"} className={tab === "settings" ? "on" : ""} onClick={() => setTab("settings")}>{t("dsh.tabs.settings")}</button>
        <button type="button" role="tab" aria-selected={tab === "stats"} className={tab === "stats" ? "on" : ""} onClick={() => setTab("stats")}>{t("dsh.tabs.stats")}</button>
      </div>
      {err && <div className="pd-banner error">{err}</div>}
      {tab === "settings" && (
        <div className="pd-panel">
          <Field label={t("dsh.defaultModel")} htmlFor="dsh-default-model" hint={t("dsh.defaultModelHint")} flush>
            <Select id="dsh-default-model" className="pd-select" value={modelValue} label={t("dsh.defaultModel")} onChange={patchModel}
              options={[{ value: "", label: t("dsh.noDefaultModel") }, ...modelOptions]} />
            {!modelOptions.length && <input className="inp" placeholder="connectionId|model" value={modelValue} onChange={(e) => patchModel(e.target.value)} />}
          </Field>
          <Field label={t("dsh.availableIntervals")} group flush>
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
          </Field>
          <Field label={t("dsh.defaultInterval")} htmlFor="dsh-default-interval" hint={t("dsh.intervalHint")} flush>
            <Select id="dsh-default-interval" className="pd-select" value={settings.defaultInterval} label={t("dsh.defaultInterval")}
              onChange={(v) => setSettings({ ...settings, defaultInterval: v })}
              options={settings.availableIntervals.map((iv) => ({ value: iv, label: t(`dsh.intervals.${iv}`) }))} />
          </Field>
          <label className="pd-check"><input type="checkbox" checked={settings.thinkingOff} onChange={(e) => setSettings({ ...settings, thinkingOff: e.target.checked })} />{t("dsh.thinkingOff")}</label>
          <Field label={t("dsh.parallel")} htmlFor="dsh-parallel" flush>
            <input id="dsh-parallel" className="inp" type="number" min={1} max={100} value={settings.parallelDashboards} onChange={(e) => setSettings({ ...settings, parallelDashboards: Number(e.target.value) || 1 })} />
          </Field>
          <Field label={t("dsh.timeout")} htmlFor="dsh-timeout" flush>
            <input id="dsh-timeout" className="inp" type="number" min={1} max={60} value={settings.dashboardTimeoutMinutes} onChange={(e) => setSettings({ ...settings, dashboardTimeoutMinutes: Number(e.target.value) || 5 })} />
          </Field>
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
                <div><b>{usd(stats.kpis.costUsd ?? 0)}</b><span>{t("dsh.kpi.cost")}</span></div>
              </div>
              {stats.days.length > 0 && (
                <div className="pd-panel">
                  <h3>{t("dsh.chart.cost")}</h3>
                  <DatavizChart type="stacked_bar" spec={{ yAxis: "USD" }}
                    height={180} ariaLabel={t("dsh.chart.cost")}
                    data={{
                      labels: stats.days.map((d) => d.day.slice(8)),
                      series: [
                        { name: t("dsh.chart.refresh"), values: stats.days.map((d) => Number(d.costRefreshUsd.toFixed(2))) },
                        { name: t("dsh.chart.chat"), values: stats.days.map((d) => Number(d.costChatUsd.toFixed(2))) },
                      ],
                    }} />
                  <h3>{t("dsh.chart.tokens")}</h3>
                  <DatavizChart type="line" spec={{ yAxis: t("dsh.table.tokens") }} height={180} ariaLabel={t("dsh.chart.tokens")}
                    data={{
                      labels: stats.days.map((d) => d.day.slice(8)),
                      series: [
                        { name: t("dsh.chart.tokensIn"), values: stats.days.map((d) => d.tokensIn) },
                        { name: t("dsh.chart.tokensOut"), values: stats.days.map((d) => d.tokensOut) },
                      ],
                    }} />
                </div>
              )}
              <div className="nb-use-users">
                <table className="t">
                  <thead><tr>
                    <th>{t("dsh.table.user")}</th><th>{t("dsh.table.dashboards")}</th><th>{t("dsh.table.runs")}</th>
                    <th>{t("dsh.table.generations")}</th><th>{t("dsh.table.tokens")}</th><th>{t("dsh.table.costRefresh")}</th>
                    <th>{t("dsh.table.costChat")}</th><th>{t("dsh.table.total")}</th><th>{t("dsh.table.last")}</th>
                  </tr></thead>
                  <tbody>
                    {stats.items.map((it) => (
                      <tr key={it.userId}>
                        <td><b>{it.email}</b></td><td>{it.dashboards}</td>
                        <td className="small nowrap">{it.okRuns} / {it.failedRuns}</td><td>{it.chartGenerations}</td>
                        <td className="nowrap">{n(it.tokensIn + it.tokensOut)}</td>
                        <td className="nowrap">{usd(it.costRefreshUsd)}</td><td className="nowrap">{usd(it.costChatUsd)}</td>
                        <td className="nowrap"><b>{usd(it.costUsd)}</b></td>
                        <td className="small nowrap">{it.lastRefreshAt ? new Date(it.lastRefreshAt).toLocaleString(ctx.locale) : "—"}</td>
                      </tr>
                    ))}
                    {!stats.items.length && <tr><td colSpan={9} className="muted">{t("dsh.noStats")}</td></tr>}
                  </tbody>
                </table>
              </div>
            </>
          )}
        </>
      )}
    </>
  );
}

export default function Routes(ctx: PluginHostContext) {
  const { i18n } = useTranslation();
  installPluginMessages(i18n);
  return ctx.admin ? <AdminDashboards ctx={ctx} /> : <UserDashboards ctx={ctx} />;
}
