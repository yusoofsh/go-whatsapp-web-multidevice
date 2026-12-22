# syntax=docker/dockerfile:1
FROM golang:1.28rc1-alpine3.25@sha256:f62017a298229283c5a023ccb5eb77c8d22bfd33641d24e8fcd40f969cdaf981 AS builder
RUN apk add --no-cache gcc musl-dev
WORKDIR /build
COPY src/go.mod src/go.sum ./
RUN go mod download
COPY src/ ./
RUN CGO_ENABLED=1 go build -trimpath -ldflags='-w -s' -o /app/whatsapp .

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk add --no-cache ca-certificates tzdata ffmpeg libwebp-tools poppler-utils su-exec \
    && addgroup -g 20000 gowa \
    && adduser -D -u 20001 -G gowa gowauser
WORKDIR /app
COPY --from=builder /app/whatsapp /app/whatsapp
COPY docker/entrypoint.sh /entrypoint.sh
RUN chmod 755 /entrypoint.sh \
    && mkdir -p /app/storages /app/statics \
    && chown -R gowauser:gowa /app
ENV MCP_ENABLED=true MCP_STREAMING_ENABLED=true MCP_STREAM_PORT=3001
EXPOSE 3001
LABEL org.opencontainers.image.source="https://github.com/yusoofsh/go-whatsapp-web-multidevice" \
      org.opencontainers.image.description="Native Go GOWA with OAuth, MCP history, private attachments and durable event streaming" \
      org.opencontainers.image.licenses="MIT"
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD wget -q -O /dev/null http://127.0.0.1:3001/healthz || exit 1
ENTRYPOINT ["/entrypoint.sh"]
CMD ["rest"]
