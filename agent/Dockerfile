# The Printstudio agent: one static binary on an empty image, for every architecture Home Assistant runs
# on. Built by .github/workflows/ci.yaml; the builder runs on the build machine's own architecture and
# cross-compiles.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/printstudio-agent ./cmd/printstudio-agent

FROM scratch
ARG VERSION=dev
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/printstudio-agent /printstudio-agent
LABEL io.hass.type="addon" \
      io.hass.version="$VERSION" \
      org.opencontainers.image.title="Printstudio-agent" \
      org.opencontainers.image.source="https://github.com/commercus/home-assistant-apps"
ENV PRINTSTUDIO_AGENT_DATA=/data
ENTRYPOINT ["/printstudio-agent"]
