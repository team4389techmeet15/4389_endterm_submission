#!/usr/bin/env bash
# Runs the macOS Seatbelt (sandbox-exec) independent runtime egress gate (DA-12, DA-17).
set -euo pipefail

repo_root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$repo_root"

export PATH="$HOME/.foundry/bin:/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$PATH"

echo "Running macOS Seatbelt runtime egress gate (model + RPC fixtures, keep-alive reuse, negative controls)..."
go test -race -count=1 -v ./internal/app -run '^TestSeatbeltRuntimeEgressGate$'
