# Multica runtime image.
#
# Everything that needs the network is downloaded by scripts/prepare.sh on the
# host and copied in from ./offline. The build itself is offline: apt runs with
# --network=none and nothing in this file fetches from the internet.
#
# Rebuild assets with:  ./scripts/prepare.sh
# Build image with:     docker compose build

FROM ubuntu:24.04

ARG DEBIAN_FRONTEND=noninteractive
ARG NODE_VERSION=v24.24.0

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
COPY offline/node-${NODE_VERSION}-linux-x64.tar.xz /tmp/node.tar.xz
RUN tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 \
 && rm -f /tmp/node.tar.xz \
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
RUN chmod 0755 /usr/local/bin/multica && multica version

# ---------------------------------------------------------------------------
# 5. Runtime user + entrypoint.
#    UID/GID 1000 matches the usual first user on the host, so bind mounts
#    under /workspace stay writable without chown.
# ---------------------------------------------------------------------------
COPY scripts/render-config.py /usr/local/bin/render-config
COPY scripts/entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod 0755 /usr/local/bin/render-config /usr/local/bin/docker-entrypoint.sh \
 && mkdir -p /workspace /home/ubuntu/.multica \
 && chown -R ubuntu:ubuntu /workspace /home/ubuntu

USER ubuntu
WORKDIR /workspace

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["daemon"]