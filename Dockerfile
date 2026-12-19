FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION:-dev}" -o /out/nabu-plugin-dashboards ./cmd/nabu-plugin-dashboards
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/nabu-plugin-dashboards /nabu-plugin-dashboards
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/nabu-plugin-dashboards"]
CMD ["serve"]
