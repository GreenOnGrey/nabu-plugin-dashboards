# nabu-plugin-dashboards

Dashboards plugin stub of Nabu (FTR.NAB.DSH-0001). It is a separate service with its own PostgreSQL database and a Module Federation UI. In this version it provides empty section placeholders, lifecycle handling for user data and a `dashboards.refresh` job stub; real dashboards are the next feature.

The plugin checks core-signed JWTs against the core JWKS, serves `/healthz` and the manifest, exposes an empty MCP tool list, handles `user.archived`, `user.restored` and `user.purged` idempotently and serves its UI under `/plugins/dashboards/ui/`.

## Local checks

```sh
go test ./...
go build ./...
cd web && npm ci && npm run lint && npm test && npm run build
```
