# The aqt-rig hub. Build from the repo root: docker build -f hub/Dockerfile .
FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/aqt-rig-hub ./cmd/aqt-rig-hub \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/aqt-rig-hub /aqt-rig-hub
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
ENV AQT_RIG_HUB_ADDR=:8080 AQT_RIG_HUB_DATA=/data
EXPOSE 8080
VOLUME /data
HEALTHCHECK --interval=30s --timeout=6s --start-period=5s CMD ["/aqt-rig-hub", "healthcheck"]
ENTRYPOINT ["/aqt-rig-hub"]
