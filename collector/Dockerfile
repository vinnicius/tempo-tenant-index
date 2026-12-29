FROM golang:1.27 AS build
RUN CGO_ENABLED=0 go install go.opentelemetry.io/collector/cmd/builder@v0.167.0
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 builder --config=builder.yaml

FROM alpine:3
COPY --from=build /out/otelcol-index /otelcol-index
USER 10001
ENTRYPOINT ["/otelcol-index"]
