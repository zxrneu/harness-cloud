# Multi-arch OCI image for the TypeScript dsh-cloud control plane (Host Socket / Sibling Container mode).
# Runs the Node.js 24+ TypeScript control plane talking to the host Podman (podman.sock) or Docker (docker.sock)
# engine without requiring --privileged or nested container storage, and reuses images/cloud-entrypoint.sh.

# Requires Node.js 24+ for built-in node:sqlite (DatabaseSync); do not downgrade below node:24.
ARG NODE_IMAGE=node:24-alpine

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS builder

ARG NPM_REGISTRY=

WORKDIR /src

RUN if [ -n "${NPM_REGISTRY}" ]; then \
      npm config set registry "${NPM_REGISTRY}"; \
    fi \
    && npm install -g pnpm@11 \
    && if [ -n "${NPM_REGISTRY}" ]; then \
      pnpm config set registry "${NPM_REGISTRY}"; \
    fi

COPY ts/package.json ts/pnpm-lock.yaml ts/pnpm-workspace.yaml ts/tsconfig.json ./ts/
COPY ts/scripts ./ts/scripts
COPY ts/src ./ts/src
COPY internal/admin/assets ./internal/admin/assets

WORKDIR /src/ts
RUN pnpm install --frozen-lockfile \
    && pnpm run build \
    && pnpm prune --prod

FROM ${NODE_IMAGE} AS runtime

ARG ALPINE_MIRROR=mirrors.aliyun.com

RUN if [ -n "${ALPINE_MIRROR}" ] && [ -f /etc/apk/repositories ]; then \
      sed -i "s|dl-cdn.alpinelinux.org|${ALPINE_MIRROR}|g" /etc/apk/repositories; \
    fi \
    && apk add --no-cache \
      ca-certificates \
      docker-cli \
      podman-remote \
      tzdata \
    && mkdir -p /data /opt/dsh-cloud \
    && chmod 0755 /data /opt/dsh-cloud

COPY --from=builder /src/ts/package.json /opt/dsh-cloud/package.json
COPY --from=builder /src/ts/dist /opt/dsh-cloud/dist
COPY --from=builder /src/ts/node_modules /opt/dsh-cloud/node_modules
COPY images/cloud-entrypoint.sh /usr/local/bin/dsh-cloud-entrypoint

RUN printf '#!/bin/sh\nexec node /opt/dsh-cloud/dist/cli.js "$@"\n' > /usr/local/bin/dsh-cloud \
    && chmod 0755 /usr/local/bin/dsh-cloud /usr/local/bin/dsh-cloud-entrypoint

ENV NODE_ENV=production \
    DSH_CLOUD_LISTEN=0.0.0.0:8090 \
    DSH_CLOUD_LLM_PROXY_LISTEN=127.0.0.1:18091 \
    DSH_CLOUD_DATA_DIR=/data \
    DSH_CLOUD_ADMIN_ASSETS_DIR=/opt/dsh-cloud/dist/assets

EXPOSE 8090
VOLUME ["/data"]

ENTRYPOINT ["/usr/local/bin/dsh-cloud-entrypoint"]
