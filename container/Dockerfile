# syntax=docker/dockerfile:1
#
# Cloudflare runs this on linux/amd64, which is also the only architecture protoc ships a release
# binary for — so the platform is pinned by both ends and there is nothing to negotiate.

ARG GO_VERSION=1.24
ARG DEBIAN_RELEASE=bookworm

# Bumping protoc means bumping the checksum with it; the digest comes straight from the release
# asset (gh api repos/protocolbuffers/protobuf/releases/tags/vNN --jq '.assets[].digest').
ARG PROTOC_VERSION=36.0
ARG PROTOC_SHA256=bc8211ce760bd43ee21ddc145d6d9dbaeeabae205267a79d9054a240e367d4b4

# protobuf-net.dev resolves imports in the browser from the .proto corpus that
# protobuf-net.Reflection embeds, so this service carries the same corpus: a schema that compiles
# there should not fail here for want of an import. Bump this alongside the site's engine version.
ARG PROTOBUF_NET_TAG=3.3.21

# alpine only builds the binary; CGO is off, so nothing musl-linked survives into the final image
FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /protocd .

FROM debian:${DEBIAN_RELEASE}-slim AS protoc
ARG PROTOC_VERSION
ARG PROTOC_SHA256
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl unzip \
 && curl -fsSL -o /tmp/protoc.zip \
      "https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/protoc-${PROTOC_VERSION}-linux-x86_64.zip" \
 && echo "${PROTOC_SHA256}  /tmp/protoc.zip" | sha256sum -c - \
 && unzip -q /tmp/protoc.zip -d /opt/protoc \
 && rm /tmp/protoc.zip \
 && chmod -R a+rX /opt/protoc \
 && chmod a+x /opt/protoc/bin/protoc

FROM debian:${DEBIAN_RELEASE}-slim AS corpus
ARG PROTOBUF_NET_TAG
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && curl -fsSL -o /tmp/protobuf-net.tar.gz \
      "https://github.com/protobuf-net/protobuf-net/archive/refs/tags/${PROTOBUF_NET_TAG}.tar.gz" \
 && mkdir -p /opt/corpus \
 && tar -xzf /tmp/protobuf-net.tar.gz -C /opt/corpus --strip-components=3 \
      "protobuf-net-${PROTOBUF_NET_TAG}/src/protobuf-net.Reflection/google" \
      "protobuf-net-${PROTOBUF_NET_TAG}/src/protobuf-net.Reflection/protobuf-net" \
 && rm /tmp/protobuf-net.tar.gz \
 && find /opt/corpus -type f ! -name '*.proto' -delete \
 && chmod -R a+rX /opt/corpus \
 && test -f /opt/corpus/protobuf-net/bcl.proto

FROM debian:${DEBIAN_RELEASE}-slim
ARG PROTOBUF_NET_TAG
# protoc is dynamically linked; these two are what it needs beyond libc, and naming them is
# cheaper than discovering the omission from a container that will not start.
RUN apt-get update \
 && apt-get install -y --no-install-recommends libstdc++6 zlib1g \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 10001 --no-create-home --shell /usr/sbin/nologin protocd

COPY --from=protoc /opt/protoc /opt/protoc
COPY --from=corpus /opt/corpus /opt/corpus
COPY --from=build /protocd /usr/local/bin/protocd

USER protocd
ENV PORT=8080
ENV PROTOC_CORPUS_VERSION="protobuf-net.Reflection ${PROTOBUF_NET_TAG}"
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/protocd"]
