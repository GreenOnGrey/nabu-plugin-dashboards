import { createInstance } from "i18next";
import { renderToStaticMarkup } from "react-dom/server";
import { I18nextProvider } from "react-i18next";
import { describe, expect, it } from "vitest";
import Routes, { type PluginHostContext } from "./routes";

const ru = {
  dashboards: {
    title: "Дашборды",
    empty: "Скоро здесь появятся дашборды, которые можно будет собрать с помощью агента",
    adminEmpty: "Плагин установлен. Настройки дашбордов появятся в следующих версиях",
    healthLabel: "Статус сервиса",
    healthLoading: "проверка…",
    healthOk: "работает",
    healthError: "ошибка",
  },
};

const i18n = createInstance();
void i18n.init({ lng: "ru", resources: { ru: { translation: ru } }, interpolation: { escapeValue: false } });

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

// DSH-03: the user section is an empty state of the kit, without fake dashboards.
describe("FTR.NAB.DSH-0001 user dashboards section", () => {
  it("renders the kit Empty state with the localized stub text", () => {
    const html = renderToStaticMarkup(
      <I18nextProvider i18n={i18n}><Routes {...ctx(false)} /></I18nextProvider>,
    );
    expect(html).toContain("empty dashed");
    expect(html).toContain("Дашборды");
    expect(html).toContain("Скоро здесь появятся дашборды");
  });
});

// DSH-04: the admin section is a stub with the kit Empty and the service health.
describe("FTR.NAB.DSH-0001 admin dashboards section", () => {
  it("renders the admin stub and the health label", () => {
    const html = renderToStaticMarkup(
      <I18nextProvider i18n={i18n}><Routes {...ctx(true)} /></I18nextProvider>,
    );
    expect(html).toContain("empty dashed");
    expect(html).toContain("Плагин установлен. Настройки дашбордов появятся в следующих версиях");
    expect(html).toContain("Статус сервиса");
  });
});
