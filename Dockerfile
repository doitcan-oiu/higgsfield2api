FROM --platform=$BUILDPLATFORM node:22-alpine AS console-build
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY backend ./backend
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /out/h2api .

FROM alpine:3.22 AS runtime
RUN apk add --no-cache ca-certificates && \
    addgroup -g 10001 h2api && adduser -D -H -u 10001 -G h2api h2api && \
    mkdir -p /data /var/lib/higgsfield && \
    chown h2api:h2api /data /var/lib/higgsfield && chmod 0700 /data /var/lib/higgsfield
COPY --from=builder /out/h2api /usr/local/bin/h2api
WORKDIR /app
USER h2api:h2api
ENTRYPOINT ["h2api"]

FROM runtime AS worker
CMD ["worker"]

FROM runtime AS gateway
COPY --from=console-build /web/dist /app/console
COPY --from=console-build /web/legal /usr/share/doc/higgsfield2api/web
CMD ["serve"]
