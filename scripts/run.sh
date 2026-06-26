#!/bin/bash
set -euo pipefail

cd "$(dirname "$0")/.."

case "${1:-help}" in
  daemon)
    sudo ./bin/daemon "${@:2}"
    ;;
  agent)
    python3 -m agent.main "${@:2}"
    ;;
  build)
    make build
    ;;
  proto)
    make proto
    ;;
  *)
    echo "Usage: $0 {daemon|agent|build|proto}"
    exit 1
    ;;
esac