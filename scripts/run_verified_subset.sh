#!/usr/bin/env bash
# Run the fixed 12-instance Verified A/B experiment and official evaluation.
#
# Required environment:
#   ANTHROPIC_AUTH_TOKEN  API key (or whatever provider.api_key_env names)
#   ANTHROPIC_BASE_URL    Anthropic-compatible endpoint
#
# Usage:
#   scripts/run_verified_subset.sh
#
# Override the experiment name:
#   EXP_NAME=verified-12-r2 scripts/run_verified_subset.sh
set -euo pipefail

cd "$(dirname "$0")/.."
export PATH="$HOME/.local/bin:$HOME/.local/opt/go/bin:$PATH"

if ! command -v go >/dev/null 2>&1; then
  echo "error: go not found on PATH (looked in ~/.local/bin and ~/.local/opt/go/bin)" >&2
  exit 2
fi

if [[ -z "${ANTHROPIC_AUTH_TOKEN:-}" ]]; then
  echo "error: ANTHROPIC_AUTH_TOKEN is not set" >&2
  exit 2
fi
if [[ -z "${ANTHROPIC_BASE_URL:-}" ]]; then
  echo "error: ANTHROPIC_BASE_URL is not set" >&2
  exit 2
fi

EXP_NAME="${EXP_NAME:-verified-12}"
IDS=$(paste -sd, scripts/verified_subset_12.txt)
if [[ -z "$IDS" ]]; then
  echo "error: scripts/verified_subset_12.txt is empty" >&2
  exit 2
fi

go build -o bin/goc .

echo "instances: $IDS"
echo "name:      $EXP_NAME"
echo "config:    configs/swebench-sweep.example.json"
echo

./bin/goc experiment \
  -config configs/swebench-sweep.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl \
  -instances "$IDS" \
  -name "$EXP_NAME" \
  -eval 2>&1 | tee ".gocode/experiments/${EXP_NAME}-run.log"
