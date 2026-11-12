FROM golang:1.25-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o codereviewAI .

# Debian runtime: Claude Code install script needs glibc (not Alpine/musl).
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl git wget \
  && rm -rf /var/lib/apt/lists/* \
  && useradd -m -u 1001 -s /bin/bash appuser

USER appuser
# Claude Code CLI (auth via mounted ~/.claude/.credentials.json or CLAUDE_CODE_OAUTH_TOKEN)
RUN curl -fsSL https://claude.ai/install.sh | bash
ENV PATH="/home/appuser/.local/bin:${PATH}"

WORKDIR /home/appuser

COPY --from=builder --chown=appuser:appuser /app/codereviewAI .
COPY --from=builder --chown=appuser:appuser /app/static ./static

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -q -O /dev/null http://localhost:8080/api/v1/health || exit 1

CMD ["./codereviewAI"]
