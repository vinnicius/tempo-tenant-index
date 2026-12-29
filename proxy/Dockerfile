FROM golang:1.27 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /tempo-index-proxy .

FROM scratch
COPY --from=build /tempo-index-proxy /tempo-index-proxy
USER 10001
ENTRYPOINT ["/tempo-index-proxy"]
