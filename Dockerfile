# Multica runtime image.
#
# Everything that needs the network is downloaded by scripts/prepare.sh on the
# host and copied in from ./offline. The build itself is offline: apt runs with
# --network=none and nothing in this file fetches from the internet.
#
# Rebuild assets with:  ./scripts/prepare.sh
# Build image with:     docker compose build

# ---------------------------------------------------------------------------
# Stage 1: build the Go binaries offline with the bundled toolchain and the
# vendored modules prepared by scripts/prepare.sh. This stage only runs on the
# Ubuntu base image; the runtime stage never sees the Go toolchain or sources.
# ---------------------------------------------------------------------------
FROM ubuntu:24.04 AS build

ENV PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GOTOOLCHAIN=local \
    GOPROXY=off \
    CGO_ENABLED=0 \
    GOOS=linux \
    GOARCH=amd64 \
    GOCACHE=/tmp/go-cache \
    GOPATH=/tmp/gopath

# Toolchain versions come from scripts/versions.env (shared with
# scripts/prepare.sh, start.sh and tests/verify-image.sh).
COPY scripts/versions.env /tmp/versions.env
COPY offline/go/ /tmp/go/
RUN --network=none \
    . /tmp/versions.env \
 && test -f "/tmp/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" \
 && tar -xzf "/tmp/go/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz" -C /usr/local \
 && rm -rf /tmp/go /tmp/versions.env \
 && test "$(go version)" = "go version go${GO_VERSION} linux/${GO_ARCH}"

WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY offline/vendor/ ./vendor/

RUN --network=none \
    mkdir -p /out /licenses \
 && go build -mod=vendor -trimpath -o /out/runtime-manager ./cmd/runtime-manager \
 && go build -mod=vendor -trimpath -o /out/magpie-verify ./cmd/magpie-verify \
 && cp /usr/local/go/LICENSE /licenses/Go-LICENSE \
 && cp vendor/github.com/pelletier/go-toml/v2/LICENSE /licenses/go-toml-v2-LICENSE \
 && cp vendor/go.yaml.in/yaml/v3/LICENSE /licenses/yaml-v3-LICENSE \
 && cp vendor/go.yaml.in/yaml/v3/NOTICE /licenses/yaml-v3-NOTICE \
 && chmod 0755 /out/runtime-manager /out/magpie-verify

# The verification helper is exported from this tiny stage by tests/verify-image.sh
# and never copied into the runtime image below.
FROM scratch AS verify-helper
COPY --from=build /out/magpie-verify /magpie-verify

# ---------------------------------------------------------------------------
# Stage 2: runtime image.
# ---------------------------------------------------------------------------
FROM ubuntu:24.04

ARG DEBIAN_FRONTEND=noninteractive

# npm/pnpm are used at runtime (e.g. installing the Multica DSH profile).
# MULTICA_DSH_PROFILE_BUNDLE points the daemon at the bundle baked into the
# image; it installs it into ~/.dsh/profiles/multica on first start. The pnpm
# store lives inside the mounted DSH home so the profile survives container
# replacement.
ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    TZ=Asia/Shanghai \
    PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    NPM_CONFIG_REGISTRY=https://registry.npmmirror.com \
    MULTICA_DSH_PROFILE_BUNDLE=/opt/dsh-bundle/dsh-runtime.tgz \
    npm_config_store_dir=/home/ubuntu/.dsh/.pnpm-store \
    npm_config_node_linker=hoisted

# ---------------------------------------------------------------------------
# 1. OS packages. All .deb files were downloaded on the host by prepare.sh
#    (including GitHub CLI's official package); --network=none guarantees the
#    build cannot fetch anything.
# ---------------------------------------------------------------------------
COPY offline/debs/ /tmp/debs/
COPY offline/gh/ /tmp/gh/
RUN --network=none \
    apt-get install -y --no-install-recommends /tmp/debs/*.deb /tmp/gh/*.deb \
 && rm -rf /tmp/debs /tmp/gh /var/lib/apt/lists/* /var/cache/apt/archives/* \
 && gh --version

# ---------------------------------------------------------------------------
# 2. Node.js (dsh requires >= 24.9). Tarball was downloaded on the host.
# ---------------------------------------------------------------------------
COPY scripts/versions.env /tmp/versions.env
COPY offline/node-*-linux-*.tar.xz /tmp/
RUN --network=none \
    . /tmp/versions.env \
 && test -f "/tmp/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" \
 && tar -xJf "/tmp/node-${NODE_VERSION}-linux-${NODE_ARCH}.tar.xz" -C /usr/local --strip-components=1 \
 && rm -f /tmp/versions.env /tmp/node-*.tar.xz \
 && test "$(node --version)" = "$NODE_VERSION" \
 && node --version && npm --version

# ---------------------------------------------------------------------------
# 3. Global npm CLIs staged on the host: claude, codex, dsh, pnpm.
#    Layout: bin/* -> ../lib/node_modules/*
# ---------------------------------------------------------------------------
COPY offline/npm-global/ /usr/local/

# ---------------------------------------------------------------------------
# 4. DSH runtime bundle (built on the host) + Multica CLI.
# ---------------------------------------------------------------------------
COPY offline/dsh-bundle/ /opt/dsh-bundle/

COPY offline/bin/multica /usr/local/bin/multica
RUN chmod 0755 /usr/local/bin/multica && multica --version

# ---------------------------------------------------------------------------
# 5. Runtime manager binary (render-config subcommand), licenses, user and
#    entrypoint. UID/GID 1000 matches the usual first user on the host, so
#    bind mounts under /workspace stay writable without chown.
# ---------------------------------------------------------------------------
COPY --from=build /out/runtime-manager /usr/local/bin/runtime-manager
COPY --from=build /licenses/ /usr/share/doc/runtime-manager/
COPY scripts/entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/runtime-manager /usr/local/bin/docker-entrypoint.sh \
 && ln -sf runtime-manager /usr/local/bin/render-config \
 && ln -sf runtime-manager /usr/local/bin/multica-codex-wrapper \
 && ln -sf runtime-manager /usr/local/bin/multica-dsh-wrapper \
 && mkdir -p /workspace /home/ubuntu/.multica \
 && chown -R ubuntu:ubuntu /workspace /home/ubuntu

USER ubuntu
WORKDIR /workspace

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["daemon"]