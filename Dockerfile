# ── Build stage ──────────────────────────────────────────────────────────────
FROM golang:1.25-alpine AS builder

WORKDIR /src

# Cache dependencies before copying source
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO_ENABLED=0: modernc.org/sqlite is pure Go — no C toolchain needed
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /easydb ./cmd/easydb/

# ── Final stage ───────────────────────────────────────────────────────────────
FROM alpine:3

# ca-certificates is needed for the import-from-URL endpoint (HTTPS requests)
RUN apk add --no-cache ca-certificates && \
    adduser -D -H -u 1000 easydb

COPY --from=builder /easydb /usr/local/bin/easydb

# Persist databases and backups across container restarts
VOLUME ["/data"]

# Override the default 127.0.0.1 so the server is reachable inside Docker
ENV EASYDB_HOST=0.0.0.0
ENV EASYDB_DATA_DIR=/data

EXPOSE 8000

USER easydb

ENTRYPOINT ["easydb"]
