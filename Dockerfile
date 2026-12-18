# syntax=docker/dockerfile:1

# Multi-stage build (SPEC.md §4.11): compile a small static Go binary
# in a builder image, then copy only that binary into a minimal
# runtime image. The final image carries no Go toolchain or sources.

# ---- Builder --------------------------------------------------------
FROM golang:1.24-alpine AS build

WORKDIR /src

# Download modules first (cached layer): this layer only rebuilds when
# go.mod/go.sum change, not on every source edit.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO_ENABLED=0 produces a fully static binary (no libc dependency),
# so it runs in the tiny Alpine image below. -trimpath -s -w keep the
# binary small and reproducible. The binary embeds the IANA timezone
# database (time/tzdata is imported in cmd/steam-bot), so no tzdata
# package is needed at runtime either.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/steam-bot ./cmd/steam-bot

# ---- Runtime --------------------------------------------------------
FROM alpine:3.21

# ca-certificates is required: the bot makes HTTPS calls to Steam and
# Discord and must verify TLS. A bare `scratch` image has no CA bundle.
RUN apk add --no-cache ca-certificates \
 && addgroup -S steam-bot \
 && adduser -S steam-bot -G steam-bot \
 && mkdir -p /data \
 && chown steam-bot:steam-bot /data

COPY --from=build /out/steam-bot /steam-bot

USER steam-bot
ENV DATA_DIR=/data
VOLUME ["/data"]

ENTRYPOINT ["/steam-bot"]
