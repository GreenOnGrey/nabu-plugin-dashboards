# nabu-plugin-dashboards

Dashboards and standalone visualizations plugin of Nabu (FTR.NAB.DSH-0002). It is a separate service with its own PostgreSQL database, MCP tools, background refresh jobs and a Module Federation UI with ECharts charts and a 12-column drag/resize grid.

The plugin checks core-signed JWTs against the core JWKS, serves `/healthz`, manifest and MCP dashboard tools, generates data through the core model gateway with JSON Schema contract validation and three attempts, syncs `dashboards.refresh` jobs with core time zones, serves admin settings and statistics, and handles user lifecycle events idempotently. UI is served under `/plugins/dashboards/ui/`.

## Local checks

```sh
go test ./...
go build ./...
cd web && npm ci && npm run lint && npm test && npm run build
```
