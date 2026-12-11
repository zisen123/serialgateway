# Linux test-bed image for SerialGateway.
#
# Build context is the repository root (see compose.yaml: context: ../..):
#   docker build -f tests/testbed/Dockerfile -t serialgateway-testbed:local .
#
# The base image names are overridable because some networks cannot reach
# Docker Hub directly. run.sh picks a reachable mirror automatically and
# exports SG_TESTBED_GO_IMAGE / SG_TESTBED_RUNTIME_IMAGE.
ARG GO_IMAGE=golang:1.26-bookworm
ARG RUNTIME_IMAGE=debian:bookworm-slim

FROM ${GO_IMAGE} AS build
WORKDIR /src
ENV CGO_ENABLED=0 \
    GOOS=linux
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN go build -trimpath -ldflags="-s -w" -o /out/serial-gateway ./cmd/serial-gateway/

FROM ${RUNTIME_IMAGE}
ENV DEBIAN_FRONTEND=noninteractive \
    PYTHONUNBUFFERED=1 \
    SG_TESTBED_BIN=/usr/local/bin/serial-gateway

# python3 backs board.py, faultproxy.py and the healthcheck.
RUN apt-get update \
    && apt-get install -y --no-install-recommends python3 ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/serial-gateway /usr/local/bin/serial-gateway
COPY tests/testbed/board.py tests/testbed/run.sh /opt/testbed/
RUN chmod 0755 /opt/testbed/run.sh /opt/testbed/board.py \
    && mkdir -p /srv/serialgateway \
    && chmod 0777 /srv/serialgateway

WORKDIR /srv/serialgateway
ENTRYPOINT ["/opt/testbed/run.sh"]
CMD ["serve"]
