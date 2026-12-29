FROM oven/bun:1.4.5 AS bun
FROM node:26.14.0-bookworm-slim AS build
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
WORKDIR /src/hub
COPY package.json bun.lock ./
RUN bun install --frozen-lockfile --ignore-scripts
COPY . ./
RUN bun run build

FROM build AS pilot-build
RUN bun build src/server/pilot.ts --target=node --format=esm --outfile=dist/pilot.mjs --minify

FROM golang:1.26-bookworm AS observer
WORKDIR /src
COPY observer/ ./
RUN go build -trimpath -buildmode=c-shared -ldflags="-s -w" -o /rig-hub.so .

FROM observer AS proxy
ARG TARGETARCH
RUN case "$TARGETARCH" in \
      amd64) name=amd64; checksum=12f37b25f34401284bb98c6848a96abd817fe54c2df86f698b80ba0e4e485d62 ;; \
      arm64) name=aarch64; checksum=024383924a96de212417c578734c7b293a310a34a586b6360958e31139d3d088 ;; \
      *) exit 1 ;; esac && \
    curl -fsSL "https://github.com/router-for-me/CLIProxyAPI/releases/download/v8.1.40/CLIProxyAPI_8.1.40_linux_${name}.tar.gz" -o proxy.tar.gz && \
    echo "$checksum  proxy.tar.gz" | sha256sum -c - && \
    tar -xf proxy.tar.gz cli-proxy-api LICENSE

FROM node:26.14.0-bookworm-slim AS gateway
COPY --from=proxy /src/cli-proxy-api /src/LICENSE /opt/gateway/
COPY --from=proxy /rig-hub.so /opt/gateway/plugins/
COPY --from=proxy /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
ENV HOME=/tmp
WORKDIR /tmp
USER node
ENTRYPOINT ["/opt/gateway/cli-proxy-api", "-config", "/etc/gateway/config.yaml", "-local-model"]

FROM node:26.14.0-bookworm-slim AS runtime
WORKDIR /app
RUN mkdir data && chown node:node data
COPY --from=build /src/hub/dist/index.html /src/hub/dist/server.mjs /src/hub/dist/rig-hub.cjs dist/
ENV NODE_ENV=production HUB_DATA=/app/data PORT=8787
USER node
EXPOSE 8787
HEALTHCHECK --interval=30s --timeout=3s CMD ["node","-e","fetch('http://127.0.0.1:8787/healthz').then(r=>process.exit(r.ok?0:1))"]

FROM runtime AS pilot
COPY --from=proxy /src/cli-proxy-api /src/LICENSE /rig-hub.so /opt/pilot/
COPY --from=pilot-build /src/hub/dist/pilot.mjs dist/
CMD ["node", "dist/pilot.mjs"]

FROM runtime AS hub
CMD ["node", "dist/server.mjs"]

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS access-build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY access/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /access main.go access.go

FROM hub AS itegro
COPY --from=access-build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=access-build /access /app/access

# Itegro's CLIProxy: the official 8.1.40 image, unchanged, plus the Argus observer plugin. The official image exists for amd64 only.
FROM eceasy/cli-proxy-api:v8.1.40@sha256:700a7be55fe090f152c3fb3ddd94f5ce14474797534c9c611fdbc93e6993f915 AS cliproxy
COPY --from=observer /rig-hub.so /CLIProxyAPI/plugins/rig-hub.so
