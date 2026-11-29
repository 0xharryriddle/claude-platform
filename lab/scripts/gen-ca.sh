#!/usr/bin/env bash
# Creates the lab's dev CA and the L7 certificate for the VIP (lab/certs/, git-ignored).
set -euo pipefail
dir=$(cd "$(dirname "$0")/.." && pwd)/certs
[ -f "$dir/edge.pem" ] && exit 0
mkdir -p "$dir"; cd "$dir"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 365 \
  -subj "/CN=edge-lab dev CA" -keyout ca-key.pem -out ca.pem 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=edge.local" \
  -keyout edge-key.pem -out edge.csr 2>/dev/null
printf "subjectAltName=DNS:edge.local,IP:10.100.0.1\nextendedKeyUsage=serverAuth\n" > ext.cnf
openssl x509 -req -in edge.csr -CA ca.pem -CAkey ca-key.pem -CAcreateserial -days 365 \
  -extfile ext.cnf -out edge.pem 2>/dev/null
rm -f edge.csr ext.cnf ca.srl
chmod 644 *.pem
echo "certs in $dir"
