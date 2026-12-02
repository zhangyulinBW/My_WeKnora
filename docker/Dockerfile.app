# Build extension and daemon from the same pinned source on the runtime architecture.
# 基础镜像已加国内源前缀（原: node:24-bookworm-slim@sha256:...）；digest 与上游钉扎一致
FROM --platform=$TARGETPLATFORM docker.m.daocloud.io/library/node:24-bookworm-slim@sha256:ba849c60be29959425b8734d57b8b4b7d56f98edd9504c9af091d5281095a71e AS browserskill
WORKDIR /build
# Use the same optional Debian mirror as the Go builder and runtime stages.
ARG APK_MIRROR_ARG
# This base image has no CA certificates. Install them from the original HTTP
# Debian source before swapping in a mirror: mirrors.tencent.com redirects
# apt to HTTPS, and that handshake fails without a trust store.
RUN if [ -n "$APK_MIRROR_ARG" ]; then \
        apt-get update && \
        apt-get install -y --no-install-recommends ca-certificates && \
        rm -rf /var/lib/apt/lists/* && \
        sed -i "s@deb.debian.org@${APK_MIRROR_ARG}@g" /etc/apt/sources.list.d/debian.sources; \
    fi && \
    apt-get update && \
    apt-get install -y --no-install-recommends git python3 ca-certificates curl build-essential cmake pkg-config && \
    rm -rf /var/lib/apt/lists/*
ENV RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
ENV PATH=/usr/local/cargo/bin:$PATH
# 国内镜像：static.rust-lang.org / crates.io 不可达。rustup 与 cargo 走 rsproxy.cn，
# 可用 build-arg RUSTUP_DIST_ARG 覆盖回官方源（https://static.rust-lang.org）。
ARG RUSTUP_DIST_ARG=https://rsproxy.cn
ENV RUSTUP_DIST_SERVER=${RUSTUP_DIST_ARG} RUSTUP_UPDATE_ROOT=${RUSTUP_DIST_ARG}/rustup
RUN mkdir -p /usr/local/cargo && printf '%s\n' \
    '[source.crates-io]' 'replace-with = "rsproxy-sparse"' \
    '[source.rsproxy-sparse]' 'registry = "sparse+https://rsproxy.cn/index/"' \
    '[net]' 'git-fetch-with-cli = true' \
    > /usr/local/cargo/config.toml
# build_browserskill.sh 里的 npx/pnpm 走国内 npm 镜像
ENV npm_config_registry=https://registry.npmmirror.com
# 国内网络：sh.rustup.rs 时通时断。优先走 rsproxy 的 rustup-init 镜像，
# 失败再回退官方脚本；工具链下载已由 RUSTUP_DIST_SERVER=rsproxy.cn 承载。
RUN (curl --proto '=https' --tlsv1.2 -sSf https://rsproxy.cn/rustup-init.sh -o /tmp/rustup-init.sh \
        || curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs -o /tmp/rustup-init.sh) \
    && sh /tmp/rustup-init.sh -y --profile minimal --default-toolchain stable \
    && rm -f /tmp/rustup-init.sh
COPY scripts/build_browserskill.sh scripts/browserskill-release.json ./scripts/
ARG TARGETOS
ARG TARGETARCH
RUN bash scripts/build_browserskill.sh /opt/weknora/browserskill "${TARGETOS}/${TARGETARCH}"

# Build stage
FROM docker.m.daocloud.io/library/golang:1.26-bookworm AS builder

WORKDIR /app

# 通过构建参数接收敏感信息
ARG GOPRIVATE_ARG
ARG GOPROXY_ARG
ARG GOSUMDB_ARG=off
ARG APK_MIRROR_ARG

# 设置Go环境变量
ENV GOPRIVATE=${GOPRIVATE_ARG}
ENV GOPROXY=${GOPROXY_ARG}
ENV GOSUMDB=${GOSUMDB_ARG}

# Install dependencies
RUN if [ -n "$APK_MIRROR_ARG" ]; then \
        sed -i "s@deb.debian.org@${APK_MIRROR_ARG}@g" /etc/apt/sources.list.d/debian.sources; \
    fi && \
    apt-get update && \
    apt-get install -y git build-essential libsqlite3-dev curl

# Install migrate tool
RUN go install -tags 'postgres' github.com/golang-migrate/migrate/v4/cmd/migrate@latest

# Copy go mod files. go.mod replace-points anydoc at ./third_party/anydoc-go,
# so that module's go.mod must exist before `go mod download`.
COPY go.mod go.sum ./
COPY third_party/anydoc-go/go.mod third_party/anydoc-go/go.mod
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/download cmd/download
# 国内网络访问 extensions.duckdb.org 不稳定：预置本地扩展镜像时离线安装
# （.build-cache/duckdb/<version>/<platform>/<ext>.duckdb_extension，解压版）。
# 目录常驻 .gitkeep，扩展文件不入库；缺失对应文件时 duckdb.go 回退在线安装，
# 未预置缓存的构建行为不变。
COPY .build-cache/duckdb .build-cache/duckdb
ENV DUCKDB_EXTENSION_DIR=/app/.build-cache/duckdb
RUN go run cmd/download/duckdb/duckdb.go
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod bash ./scripts/copy-licenses.sh /license-bundle

# Get version and commit info for build injection
ARG VERSION_ARG
ARG COMMIT_ID_ARG
ARG BUILD_TIME_ARG

# Set build-time variables
ENV VERSION=${VERSION_ARG}
ENV COMMIT_ID=${COMMIT_ID_ARG}
ENV BUILD_TIME=${BUILD_TIME_ARG}

# Link the anydoc parser engine (office docs converted in-process, no
# Python docreader). Default on so Hub / compose images ship a working
# engine; pass WITH_ANYDOC=0 to skip the Rust toolchain (~few minutes and
# ~1 GB of build-stage layers).
ARG WITH_ANYDOC=1
ENV RUSTUP_HOME=/usr/local/rustup CARGO_HOME=/usr/local/cargo
ENV PATH=/usr/local/cargo/bin:$PATH
# 同 browserskill 阶段：rustup/cargo 走 rsproxy.cn（见上方说明）
ARG RUSTUP_DIST_ARG=https://rsproxy.cn
ENV RUSTUP_DIST_SERVER=${RUSTUP_DIST_ARG} RUSTUP_UPDATE_ROOT=${RUSTUP_DIST_ARG}/rustup
RUN mkdir -p /usr/local/cargo && printf '%s\n' \
    '[source.crates-io]' 'replace-with = "rsproxy-sparse"' \
    '[source.rsproxy-sparse]' 'registry = "sparse+https://rsproxy.cn/index/"' \
    '[net]' 'git-fetch-with-cli = true' \
    > /usr/local/cargo/config.toml
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,target=/usr/local/cargo/git \
    if [ "$WITH_ANYDOC" = "1" ]; then \
        (for u in https://sh.rustup.rs https://rsproxy.cn/rustup-init.sh; do \
            curl --proto '=https' --tlsv1.2 -sSf --retry 5 --retry-all-errors --retry-delay 3 \
                "$u" -o /tmp/rustup-init.sh && break; \
        done) && \
        sh /tmp/rustup-init.sh -y --profile minimal --default-toolchain stable && \
        rm -f /tmp/rustup-init.sh && \
        ./scripts/build-anydoc-lib.sh; \
    fi

# Build the application with version info. Mount the Go build cache as well as
# the module cache: `COPY . .` invalidates this layer on every source change,
# and without the mount each rebuild regenerates the whole compile cache inside
# the layer (~2.7 GB), which occupies disk locally and is uploaded to the CI
# layer cache. Mounted, the cache lives outside the layer and repeated builds
# reuse compiled objects instead of recompiling from scratch. Read the Go
# version in this builder so host machines without Go still report it correctly.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    export GO_VERSION="$(go version)"; \
    if [ "$WITH_ANYDOC" = "1" ]; then \
        make build-prod GO_BUILD_TAGS=anydoc; \
    else \
        make build-prod; \
    fi
RUN --mount=type=cache,target=/go/pkg/mod cp -r /go/pkg/mod/github.com/yanyiwu/ /app/yanyiwu/

# Final stage
FROM docker.m.daocloud.io/library/debian:12.12-slim

WORKDIR /app

ARG APK_MIRROR_ARG

# Pairing derives the gateway URL from the user's page origin by default.
ENV BROWSERSKILL_BINARY=/opt/weknora/browserskill/bsk \
    BROWSERSKILL_EXTENSION_PATH=/opt/weknora/browserskill/browser-skill-weknora-0.4.1.zip
COPY --from=browserskill /opt/weknora/browserskill /opt/weknora/browserskill

# Create a non-root user first
RUN useradd -m -s /bin/bash appuser

# Install ca-certificates. With APK_MIRROR_ARG set, swap to the mirror first
# (plain-HTTP mirrors such as ustc work without a trust store) and fall back to
# the default Debian source if the mirror fails — some mirrors (e.g.
# mirrors.tencent.com) redirect apt to HTTPS, which fails before a CA bundle
# exists, while deb.debian.org itself may be unreachable from some networks.
# Same two-step order as the browserskill stage above.
RUN if [ -n "$APK_MIRROR_ARG" ]; then \
        cp /etc/apt/sources.list.d/debian.sources /tmp/debian.sources.bak && \
        sed -i "s@deb.debian.org@${APK_MIRROR_ARG}@g" /etc/apt/sources.list.d/debian.sources && \
        { apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*; } || \
        { cp /tmp/debian.sources.bak /etc/apt/sources.list.d/debian.sources && apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*; }; \
    else \
        apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*; \
    fi

# Then switch to mirror if specified and install other packages
# 国内网络：pypi.org / astral.sh 常不可达。PIP_INDEX_URL 让 pip 组件升级与
# uv 回退安装都走镜像源；astral.sh 安装器拉取失败时回退用 pip 安装 uv
# （同样提供 uv/uvx 命令，版本以镜像源提供的为准）。
ARG PIP_INDEX_URL=
ENV PIP_INDEX_URL=${PIP_INDEX_URL}
RUN if [ -n "$APK_MIRROR_ARG" ]; then \
        sed -i "s@deb.debian.org@${APK_MIRROR_ARG}@g" /etc/apt/sources.list.d/debian.sources; \
    fi && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
        build-essential postgresql-client default-mysql-client tzdata sed curl bash vim wget \
        libsqlite3-0 \
        python3 python3-pip python3-dev libffi-dev libssl-dev \
        nodejs npm \
        gosu \
        ffmpeg qpdf && \
    python3 -m pip install --break-system-packages --upgrade pip setuptools wheel && \
    mkdir -p /home/appuser/.local/bin && \
    (curl -m 60 -LsSf https://astral.sh/uv/install.sh -o /tmp/uv-install.sh && \
        CARGO_HOME=/home/appuser/.cargo UV_INSTALL_DIR=/home/appuser/.local/bin sh /tmp/uv-install.sh && \
        rm -f /tmp/uv-install.sh && \
        ln -sf /home/appuser/.local/bin/uvx /usr/local/bin/uvx && \
        chmod +x /usr/local/bin/uvx) || \
    (echo "[fallback] astral.sh 不可达，改用 pip 镜像源安装 uv" && \
        python3 -m pip install --break-system-packages uv) && \
    chown -R appuser:appuser /home/appuser && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/*

# Create data directories and set permissions
RUN mkdir -p /data/files && \
    chown -R appuser:appuser /app /data/files

# Copy migrate tool from builder stage
COPY --from=builder /go/bin/migrate /usr/local/bin/
COPY --from=builder /app/yanyiwu/ /go/pkg/mod/github.com/yanyiwu/

# Copy the binary from the builder stage
COPY --from=builder /app/config ./config
COPY --from=builder /app/scripts ./scripts
COPY --from=builder /app/migrations ./migrations
COPY --from=builder /app/dataset/samples ./dataset/samples
COPY --from=builder /root/.duckdb /home/appuser/.duckdb
COPY --from=builder /app/WeKnora .
COPY --from=builder /license-bundle/ ./

# Copy and make entrypoint script executable
COPY --from=builder /app/scripts/docker-entrypoint.sh ./scripts/docker-entrypoint.sh

# Make scripts executable
RUN chmod +x ./scripts/*.sh

# Expose ports
EXPOSE 8080


ENTRYPOINT ["./scripts/docker-entrypoint.sh"]
CMD ["./WeKnora"]
