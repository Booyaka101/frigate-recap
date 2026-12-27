FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -o /out/frigate-recap ./cmd/frigate-recap

FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ffmpeg fonts-dejavu-core tzdata ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/frigate-recap /usr/local/bin/frigate-recap

RUN useradd --system --uid 1000 recap \
    && mkdir -p /recaps \
    && chown recap:recap /recaps
USER recap
WORKDIR /recaps

LABEL org.opencontainers.image.title="frigate-recap" \
      org.opencontainers.image.description="Turn one or more days of Frigate NVR events into a single digest MP4" \
      org.opencontainers.image.source="https://github.com/Booyaka101/frigate-recap" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later"

ENTRYPOINT ["frigate-recap"]
CMD ["--help"]
