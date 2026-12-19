import { Empty } from "@green-on-grey/ui-kit";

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

/** FTR.NAB.DSH-0001: the dashboards stub has only empty states. */
export default function Routes({ admin }: PluginHostContext) {
  return <main style={{ padding: 24 }}>
    <Empty icon="chart" title={admin ? "Dashboards" : "Dashboards"} />
  </main>;
}
