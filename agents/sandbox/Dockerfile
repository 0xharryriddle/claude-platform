# Agent sandbox: a small, unprivileged environment for running tool commands.
# It holds no secrets; its only network peer is the egress proxy.
FROM alpine:3.20
RUN apk add --no-cache bash coreutils curl python3 ca-certificates procps \
 && adduser -D -u 1000 agent
COPY http-request /usr/local/bin/http-request
RUN chmod 0755 /usr/local/bin/http-request
# Only the egress proxy's development CA is trusted (mounted at runtime):
# every HTTPS connection goes through the proxy.
ENV SSL_CERT_FILE=/etc/agents/ca.pem \
    CURL_CA_BUNDLE=/etc/agents/ca.pem \
    REQUESTS_CA_BUNDLE=/etc/agents/ca.pem
USER agent
WORKDIR /workspace
