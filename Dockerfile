# syntax=docker/dockerfile:1
FROM golang:1.27.4 AS build
WORKDIR /app
RUN apt-get update && apt-get install -y ca-certificates git
COPY . ./
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o ./bin/ ./cmd/...

FROM gcr.io/distroless/base-debian13:latest AS ovm-event-sync
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /app/bin/ovm-event-sync /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/ovm-event-sync"]

FROM gcr.io/distroless/base-debian13:latest AS l2state
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /app/bin/ /usr/local/bin/
COPY ./docs/ovm-reports/ /ovm-reports/
ENTRYPOINT ["/usr/local/bin/l2state"]
