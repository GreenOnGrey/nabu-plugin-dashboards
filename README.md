# nabu-plugin-dashboards

Dashboards plugin stub of Nabu (FTR.NAB.DSH-0001). It is a separate service with its own PostgreSQL database and a Module Federation UI. In this version it provides empty section placeholders and a `dashboards.refresh` job stub; real dashboards are the next feature.

## Local checks

```sh
go test ./...
go build ./...
cd web && npm ci && npm run lint && npm test && npm run build
```
