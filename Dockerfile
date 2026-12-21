# Multi-stage Dockerfile for pr-auto-review v2.
FROM golang:1.24-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/auto-review ./cmd/auto-review

FROM ubuntu:24.04

ENV DEBIAN_FRONTEND=noninteractive \
    VAR_LIB_DIR=/var/lib

RUN apt-get update && apt-get install --yes --no-install-recommends \
    bash \
    ca-certificates \
    curl \
    git \
    gnupg \
    tini \
    && rm -rf "${VAR_LIB_DIR}/apt/lists/"*

RUN curl -fsSL https://deb.nodesource.com/setup_22.x | bash - && \
    apt-get install --yes --no-install-recommends nodejs && \
    rm -rf "${VAR_LIB_DIR}/apt/lists/"*

RUN npm install -g @anthropic-ai/claude-code && npm cache clean --force
RUN curl -fsSL https://antigravity.google/cli/install.sh | bash -s -- --dir /usr/local/bin && \
    (cp /root/.local/bin/agy /usr/local/bin/agy 2>/dev/null || true) && \
    chmod 0755 /usr/local/bin/agy 2>/dev/null || true

RUN groupadd -g 10001 reviewer && \
    useradd -u 10001 -g reviewer -m -d /home/reviewer -s /bin/bash reviewer && \
    groupadd -g 10002 rv && \
    useradd -u 10002 -g rv -M -d /home/rv -s /usr/sbin/nologin rv

RUN mkdir -p "${VAR_LIB_DIR}/auto-review/clones" \
             /var/cache/auto-review-material \
             /run/auto-review && \
    chown -R reviewer:reviewer "${VAR_LIB_DIR}/auto-review" /var/cache/auto-review-material /run/auto-review && \
    chmod 0700 "${VAR_LIB_DIR}/auto-review" "${VAR_LIB_DIR}/auto-review/clones" && \
    chmod 0755 /var/cache/auto-review-material

COPY --from=builder /out/auto-review /usr/local/bin/auto-review
RUN chmod 0755 /usr/local/bin/auto-review

WORKDIR ${VAR_LIB_DIR}/auto-review

ENV AUTO_REVIEW_CONFIG=${VAR_LIB_DIR}/auto-review/config.yaml \
    AUTO_REVIEW_RUNTIME_DIR=/run/auto-review \
    AUTO_REVIEW_CLONE_ROOT=${VAR_LIB_DIR}/auto-review/clones \
    AUTO_REVIEW_MATERIAL_ROOT=/var/cache/auto-review-material

ENTRYPOINT ["/usr/bin/tini", "-s", "--", "/usr/local/bin/auto-review"]
CMD ["daemon"]
