ARG BUILD_FROM=debian:bookworm-slim
FROM ${BUILD_FROM}

ARG FRIGATE_RECAP_VERSION=1.0.0

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       ffmpeg fonts-dejavu-core tzdata jq curl cron ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && arch="$(dpkg --print-architecture)" \
    && case "$arch" in \
         amd64) bin="frigate-recap-linux-amd64" ;; \
         arm64) bin="frigate-recap-linux-arm64" ;; \
         *) echo "unsupported architecture: $arch" >&2; exit 1 ;; \
       esac \
    && base="https://github.com/Booyaka101/frigate-recap/releases/download/v${FRIGATE_RECAP_VERSION}" \
    && curl -fsSL "${base}/${bin}" -o "/tmp/${bin}" \
    && curl -fsSL "${base}/SHA256SUMS.txt" -o /tmp/SHA256SUMS.txt \
    && (cd /tmp && grep "  ${bin}$" SHA256SUMS.txt | sha256sum -c -) \
    && install -m 0755 "/tmp/${bin}" /usr/local/bin/frigate-recap \
    && rm -f "/tmp/${bin}" /tmp/SHA256SUMS.txt

COPY run.sh /run.sh
RUN chmod a+x /run.sh

CMD ["/run.sh"]
