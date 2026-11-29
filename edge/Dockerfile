# One image for every node of the Edge Layer lab.
# Build context: the repository root (see edge/Dockerfile.dockerignore).
FROM golang:1.25-alpine AS toolchain
RUN apk add --no-cache clang llvm libbpf-dev linux-headers
ENV GOTOOLCHAIN=local CGO_ENABLED=0

FROM toolchain AS build
WORKDIR /src
COPY edge/ ./
RUN mkdir -p /out && if [ -d cmd ]; then go build -p 2 -trimpath -ldflags="-s -w" -o /out/ ./cmd/...; fi

FROM alpine:3.22
RUN apk add --no-cache bird iproute2 iptables curl socat tcpdump bpftool ethtool jq
COPY --from=build /out/ /usr/local/bin/
COPY lab/node.sh /node.sh
ENTRYPOINT ["/node.sh"]
