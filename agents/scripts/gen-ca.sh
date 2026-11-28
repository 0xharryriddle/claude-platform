#!/usr/bin/env bash
# Development-only certificate authority for the egress proxy's TLS
# termination (EC P-256, 30 days). Sandboxes trust it; nothing else should.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p ca
if [[ -s ca/ca.pem ]]; then echo "ca/ca.pem exists"; exit 0; fi
openssl ecparam -name prime256v1 -genkey -noout -out ca/ca.key
openssl req -x509 -new -key ca/ca.key -sha256 -days 30 -subj "/CN=claude-platform agents dev CA" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" -out ca/ca.pem
chmod 600 ca/ca.key
echo "wrote ca/ca.pem and ca/ca.key"
