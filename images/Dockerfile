ARG XX_IMAGE=tonistiigi/xx:1.8.0@sha256:add602d55daca18914838a78221f6bbe4284114b452c86a48f96d59aeb00f5c6
ARG GO_IMAGE=golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef
ARG RUN_IMAGE=alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6

FROM --platform=$BUILDPLATFORM ${XX_IMAGE}  AS xx

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS base-builder
# copy xx scripts to your build stage
COPY --from=xx / /
RUN apk add bash file make git clang lld patch linux-headers
ARG TARGETPLATFORM
RUN set -x && \
    xx-apk --no-cache add gcc musl-dev linux-headers

FROM --platform=$BUILDPLATFORM base-builder AS flannel-builder
COPY Makefile go.mod go.sum *.go /build/
COPY pkg /build/pkg
COPY cmd /build/cmd
WORKDIR /build
RUN mkdir dist
RUN go mod download

ARG TARGETPLATFORM
ARG TARGETARCH
ARG TAG
RUN xx-info env
# Build with xx-go so cgo (the amd64 UDP backend) cross-compiles correctly when
# the build platform differs from the target. The amd64 backend needs cgo; other
# architectures are built without it (and without the UDP backend), matching the
# Makefile's CGO_ENABLED selection.
RUN if [ "$TARGETARCH" = "amd64" ]; then export CGO_ENABLED=1; else export CGO_ENABLED=0; fi && \
    xx-go build -o dist/flanneld \
      -ldflags "-s -w -X github.com/flannel-io/flannel/pkg/version.Version=${TAG} -extldflags \"-static\"" .
RUN export GOOS=$(xx-info os) &&\
    export GOARCH=$(xx-info arch) &&\
    CGO_ENABLED=0 go build -o dist/install-conf ./cmd/install_conf/
RUN git clone https://github.com/kubernetes-sigs/iptables-wrappers.git /iptables-wrapper
WORKDIR /iptables-wrapper
RUN git checkout bfef9e5087a198b50a4124bb9ce9d2c7c99025dd
RUN export GOOS=$(xx-info os) &&\
    export GOARCH=$(xx-info arch) &&\
    export ARCH=$(xx-info arch) &&\
    make build

FROM ${RUN_IMAGE}
RUN apk update && apk upgrade
RUN apk add --no-cache iproute2 ca-certificates nftables iptables strongswan iptables-legacy && update-ca-certificates
RUN apk add wireguard-tools --no-cache --repository http://dl-cdn.alpinelinux.org/alpine/edge/community
COPY --from=flannel-builder /build/dist/flanneld /opt/bin/flanneld
COPY --from=flannel-builder /build/dist/install-conf /opt/bin/install-conf
COPY dist/mk-docker-opts.sh /opt/bin/
COPY --from=flannel-builder /iptables-wrapper/bin/iptables-wrapper /usr/sbin
# check manually that iptables-legacy and iptables-nft are present since
# iptables-wrapper-installer.sh sanity check doesn't work for multi-arch build
RUN which iptables-legacy && which iptables-nft
RUN /usr/sbin/iptables-wrapper install


ENTRYPOINT ["/opt/bin/flanneld"]

