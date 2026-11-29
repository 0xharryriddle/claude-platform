#!/usr/bin/env bash
# Builds the lab image and starts every node.
set -euo pipefail
cd "$(dirname "$0")/.."
scripts/gen-ca.sh
docker compose build
export BFD=0
[[ "${1:-}" == --bfd ]] && export BFD=1
# Docker Desktop's VM runs br_netfilter, so Docker's DOCKER-INTERNAL rules drop
# bridged packets whose destination is outside the network's subnet (routed lab
# traffic such as the VIP). Accept traffic that stays between the lab's bridges.
docker run --rm --privileged --net=host --entrypoint sh edge-lab -c \
  'iptables -C DOCKER-USER -i edge-+ -o edge-+ -j ACCEPT 2>/dev/null || iptables -I DOCKER-USER -i edge-+ -o edge-+ -j ACCEPT'
docker compose up -d --force-recreate --remove-orphans
