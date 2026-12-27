ARG BUILD_FROM=python:3.12-slim
FROM ${BUILD_FROM}

ARG FRIGATE_RECAP_VERSION=0.3.0

RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       ffmpeg fonts-dejavu-core tzdata jq curl cron ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir "frigate-recap==${FRIGATE_RECAP_VERSION}"

COPY run.sh /run.sh
RUN chmod a+x /run.sh

CMD ["/run.sh"]
