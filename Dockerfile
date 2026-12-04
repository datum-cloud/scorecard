# syntax=docker/dockerfile:1

FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/scorecard .

FROM alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc AS litestream
SHELL ["/bin/ash", "-o", "pipefail", "-c"]
ARG LITESTREAM_VERSION=0.5.19
ARG LITESTREAM_SHA256=35d6df14ea5462e442a56f819318a6fd305ae7d9f8a5d9b71b27662124c2ec87
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates
RUN set -eux; \
    wget -qO /tmp/litestream.tar.gz \
      "https://github.com/benbjohnson/litestream/releases/download/v${LITESTREAM_VERSION}/litestream-${LITESTREAM_VERSION}-linux-x86_64.tar.gz"; \
    echo "${LITESTREAM_SHA256}  /tmp/litestream.tar.gz" | sha256sum -c -; \
    mkdir -p /out; \
    tar -xzf /tmp/litestream.tar.gz -C /out litestream; \
    rm /tmp/litestream.tar.gz

FROM alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates \
    && addgroup -S -g 65532 scorecard \
    && adduser -S -D -H -u 65532 -G scorecard scorecard \
    && mkdir -p /data \
    && chown scorecard:scorecard /data
COPY --from=build /out/scorecard /usr/local/bin/scorecard
COPY --from=litestream /out/litestream /usr/local/bin/litestream
COPY deploy/litestream.yml /etc/litestream.yml
COPY deploy/entrypoint.sh /usr/local/bin/entrypoint.sh
USER 65532:65532
WORKDIR /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
