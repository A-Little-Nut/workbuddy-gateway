# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build

# The default Go proxy is unreachable from CN hosts; override when building
# elsewhere with --build-arg GOPROXY=https://proxy.golang.org,direct
ARG GOPROXY=https://goproxy.cn,direct
ARG VERSION=dev
ENV GOPROXY=${GOPROXY}

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X git.nite07.com/nite/workbuddy-gateway/internal/version.Version=${VERSION}" \
    -o /out/wb2api ./cmd/wb2api

FROM alpine:3.22
RUN adduser -D -H -u 10001 wb
WORKDIR /app
COPY --from=build /out/wb2api /usr/local/bin/wb2api
COPY tasks /app/tasks
USER wb
EXPOSE 7863
ENTRYPOINT ["wb2api", "-config", "/app/config.json"]
