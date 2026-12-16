FROM golang:1.27-alpine AS builder

# CGO is required for goheif (HEIC/HEIF decoding via libde265)
RUN apk add --no-cache gcc g++ musl-dev libde265-dev
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o dukecam .

FROM alpine:3.25
# libde265 runtime library required by goheif; tzdata for local timestamps
RUN apk add --no-cache ca-certificates libde265 tzdata \
 && addgroup -S -g 1000 dukecam \
 && adduser -S -D -H -u 1000 -G dukecam dukecam \
 && mkdir -p /data/photos /data/thumbs && chown -R 1000:1000 /data
WORKDIR /app
COPY --from=builder /build/dukecam .
COPY --from=builder /build/templates ./templates
COPY --from=builder /build/static ./static
COPY --from=builder /build/comparison ./comparison

# Runs as an unprivileged user. The photo directory must be writable by this
# uid (docker-compose.yml sets it; default 1000).
USER 1000:1000
EXPOSE 4010
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -q -O /dev/null "http://127.0.0.1:${PORT:-4010}/api/health" || exit 1
CMD ["./dukecam"]
