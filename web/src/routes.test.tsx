import { createInstance } from "i18next";
import { renderToStaticMarkup } from "react-dom/server";
import { I18nextProvider } from "react-i18next";
import { describe, expect, it } from "vitest";
import Routes, { type PluginHostContext } from "./routes";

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
