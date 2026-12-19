import { useEffect, useState } from "react";
import type { i18n as I18n } from "i18next";
import { useTranslation } from "react-i18next";
import { Empty } from "@green-on-grey/ui-kit";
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

/** FTR.NAB.DSH-0001: the dashboards screens use the host i18n instance. */
function installPluginMessages(i18n: I18n): void {
  for (const [lng, messages] of Object.entries(pluginMessages)) {
    i18n.addResourceBundle(lng, "translation", messages, true, true);
  }
}

type Health = "loading" | "ok" | "error";

function AdminDashboards({ apiFetch }: { apiFetch: PluginHostContext["apiFetch"] }) {
  const { t } = useTranslation();
  const [health, setHealth] = useState<Health>("loading");
  useEffect(() => {
    let alive = true;
    apiFetch("/admin/api/v1/plugins/dashboards/state")
      .then((res) => { if (alive) setHealth(res.ok ? "ok" : "error"); })
      .catch(() => { if (alive) setHealth("error"); });
    return () => { alive = false; };
  }, [apiFetch]);
  return (
    <main className="page plugin-dashboards-page">
      <h1>{t("dashboards.title")}</h1>
      <Empty icon="chart" title={t("dashboards.title")}>{t("dashboards.adminEmpty")}</Empty>
      <p className="small muted">
        {t("dashboards.healthLabel")}: {health === "loading" ? t("dashboards.healthLoading") : health === "ok" ? t("dashboards.healthOk") : t("dashboards.healthError")}
      </p>
    </main>
  );
}

/** FTR.NAB.DSH-0001: the dashboards stub shows empty states only. */
export default function Routes({ admin, apiFetch }: PluginHostContext) {
  const { t, i18n } = useTranslation();
  installPluginMessages(i18n);
  if (admin) return <AdminDashboards apiFetch={apiFetch} />;
  return (
    <main className="page plugin-dashboards-page">
      <Empty icon="chart" title={t("dashboards.title")}>{t("dashboards.empty")}</Empty>
    </main>
  );
}
