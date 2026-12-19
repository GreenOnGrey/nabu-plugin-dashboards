# AGENTS.md — nabu-plugin-dashboards

Guide for coding agents and developers working in this repository.

## Workspace

`nabu-plugin-dashboards` is the dashboards plugin stub of Nabu (FTR.NAB.DSH-0001). It is checked out next to `nabu-core`, `nabu-web`, `nabu`, `installer` and `hammurapi-specs`.

- Read `hammurapi-specs/specs/NAB/PLG/FTR.NAB.PLG-0001/` and `hammurapi-specs/specs/NAB/DSH/FTR.NAB.DSH-0001/` before changing behaviour.
- The plugin must not import `internal` packages of `nabu-core`; its contract is the plugin API (signed tokens, MCP, jobs, lifecycle events).
- The UI uses `@green-on-grey/ui-kit`; its Module Federation remote is `nabu_plugin_dashboards` and it exposes `./routes`; shared dependencies are the singletons in `nabu/docs/plugin-development.md`.
- English for code, comments, docs, CI, logs and messages.

## Stack and layout

Go 1.27, Postgres, goose, chi; React 19, TypeScript, Vite, Module Federation, `@green-on-grey/ui-kit`.

```text
cmd/nabu-plugin-dashboards/  serve | migrate | version
internal/plugin/             HTTP server, manifest, MCP and job endpoints
migrations/                  goose migrations of the plugin database
web/                         React UI remote
plugin.yaml                  reference manifest
deploy/versions.env          DEPLOY_WORKFLOW_REF, CHART_VERSION
```

## Checks and rules

```sh
go test ./...
go build ./...
cd web && npm ci && npm run lint && npm test && npm run build
```

- The plugin owns its database; it never accesses core tables. Core lifecycle events (`user.archived`, `user.restored`, `user.purged`) must be handled without deleting data on disable/archive.
- Live operations must be visible in the core unified audit; the core records plugin requests, tools and jobs.
- Migrations are expand-only with a `Down`.
- Do not commit, tag or push unless asked.

## Releases

A tag `vX.Y.Z` builds the image, rolls it out through `nabu/.github/workflows/deploy-component.yml` with component `nabu-plugin-dashboards`, and opens a version PR in `installer`.
