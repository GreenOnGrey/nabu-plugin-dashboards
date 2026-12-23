import { createInstance } from "i18next";
import { renderToStaticMarkup } from "react-dom/server";
import { I18nextProvider } from "react-i18next";
import { describe, expect, it } from "vitest";
import Routes, { chatCard, chatSteps, hasLiveAssistant, isFinalChatAnswer, sortChatMessages, type PluginHostContext } from "./routes";

const i18n = createInstance();
void i18n.init({ lng: "ru", resources: {}, interpolation: { escapeValue: false } });

function ctx(admin: boolean): PluginHostContext {
  return {
    pluginId: "dashboards",
    basePath: admin ? "/admin/plugins/dashboards" : "/plugins/dashboards",
    admin,
    locale: "ru",
    theme: "light",
    user: { id: "u1", email: "u@example.org", name: "User", isAdmin: admin },
    navigate: () => {},
    apiFetch: async () => new Response(JSON.stringify({ available: true }), { status: 200 }),
  };
}

// DSH2-01: the user section starts with the kit Empty loading state and the localized title.
describe("FTR.NAB.DSH-0002 user dashboards section", () => {
  it("renders the loading state with the plugin locale", () => {
    const html = renderToStaticMarkup(
      <I18nextProvider i18n={i18n}><Routes {...ctx(false)} /></I18nextProvider>,
    );
    expect(html).toContain("empty dashed");
    expect(html).toContain("Загрузка…");
  });
});

// DSH2-34: the admin section loads plugin settings instead of the old stub.
describe("FTR.NAB.DSH-0002 admin dashboards section", () => {
  it("renders the loading state of the admin section", () => {
    const html = renderToStaticMarkup(
      <I18nextProvider i18n={i18n}><Routes {...ctx(true)} /></I18nextProvider>,
    );
    expect(html).toContain("empty dashed");
    expect(html).toContain("Загрузка…");
  });
});

describe("dashboard chat answer waiting", () => {
  const base = { id: "m1", role: "assistant" as const, text: "", createdAt: "2026-01-01T00:00:00.000Z" };
  it("ignores a card message and waits for the reply to the user message", () => {
    expect(isFinalChatAnswer({ ...base, id: "card", status: "done", card: { pluginId: "dashboards", cardId: "c1", cardKey: "visualization", payload: { visualizationId: "v1" } }, replyTo: null }, "u1")).toBe(false);
    expect(isFinalChatAnswer({ ...base, id: "answer", status: "streaming", replyTo: "u1" }, "u1")).toBe(false);
    expect(isFinalChatAnswer({ ...base, id: "answer", status: "done", replyTo: "u1" }, "u1")).toBe(true);
    expect(isFinalChatAnswer({ ...base, id: "answer", status: "done", replyTo: "other" }, "u1")).toBe(false);
  });
  it("does not add a synthetic placeholder while a live assistant message exists", () => {
    expect(hasLiveAssistant([{ ...base, status: "streaming" }])).toBe(true);
    expect(hasLiveAssistant([{ ...base, status: "done" }])).toBe(false);
    expect(hasLiveAssistant([{ ...base, status: "done", card: { cardId: "c1", payload: { visualizationId: "v1" } } }])).toBe(false);
  });
});

describe("dashboard chat progress and cards", () => {
  const base = { id: "m1", role: "assistant" as const, text: "", createdAt: "2026-01-01T00:00:00.000Z" };
  it("maps toolSteps into kit steps", () => {
    const steps = chatSteps({ ...base, toolSteps: [{ id: "s1", server: "dashboards", tool: "dashboard_get", summary: "dashboards: dashboard_get — ok", status: "done" }] });
    expect(steps).toEqual([{ id: "s1", text: "dashboards: ok", title: "dashboards: dashboard_get — ok", status: "done", subagents: undefined }]);
  });
  it("recognizes only dashboard visualization cards", () => {
    expect(chatCard({ ...base, card: { pluginId: "dashboards", cardId: "v1", cardKey: "visualization", payload: { visualizationId: "v1" } } })?.cardId).toBe("v1");
    expect(chatCard({ ...base, card: { pluginId: "other", cardId: "v1", cardKey: "visualization", payload: { visualizationId: "v1" } } })).toBeNull();
  });
  it("sorts history oldest first", () => {
    expect(sortChatMessages([{ ...base, id: "b", createdAt: "2026-01-01T00:00:02.000Z" }, { ...base, id: "a", createdAt: "2026-01-01T00:00:01.000Z" }]).map((m) => m.id)).toEqual(["a", "b"]);
  });
});
