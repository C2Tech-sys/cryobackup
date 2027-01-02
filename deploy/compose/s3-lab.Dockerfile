# The LAB S3 target: Versity S3 Gateway, built from source (ADR 0049). Lab only (compose
# profile "lab"); never a production target.
#
# The Go module proxy serves the pinned release, verified against the checksum database
# (sum.golang.org, left at its default: never switch the checksum database off). To move to
# a newer release, change VERSITY_VERSION here, in docker-compose.yml, .env.example and
# compose_test.go; CI builds the image and runs test/lab/s3-rules.py against it.
#
# `versitygw --version` reports "git": the upstream release ldflags are not applied. Build
# context is deploy/compose (see docker-compose.yml); nothing is copied in.
ARG GO_IMAGE=golang:1.27.5-trixie
ARG RUNTIME_IMAGE=debian:13.8-slim

# ---- build versitygw (static, no cgo) ----------------------------------------
FROM ${GO_IMAGE} AS build
ARG VERSITY_VERSION=v1.12.0
ENV CGO_ENABLED=0 \
    GOFLAGS=-mod=mod \
    GOBIN=/out
RUN set -eu; \
    test -n "${VERSITY_VERSION}" || { echo "VERSITY_VERSION is required" >&2; exit 1; }; \
    go install -trimpath -ldflags "-s -w" "github.com/versity/versitygw/cmd/versitygw@${VERSITY_VERSION}"; \
    test -x /out/versitygw

# ---- the image ---------------------------------------------------------------
# curl is for the health check and for s3-init.sh, which runs in this image.
# /data: buckets (the objects), versions (older versions), iam (the lab users). The object
# metadata lives in extended attributes, so the volume's file system must support them.
FROM ${RUNTIME_IMAGE}
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 10002 s3lab \
 && useradd --uid 10002 --gid 10002 --create-home --shell /usr/sbin/nologin s3lab \
 && install -d -o 10002 -g 10002 -m 0750 /data /data/buckets /data/versions /data/iam
COPY --from=build /out/versitygw /usr/local/bin/
USER 10002:10002
VOLUME /data
EXPOSE 9000
ENTRYPOINT ["/usr/local/bin/versitygw"]
