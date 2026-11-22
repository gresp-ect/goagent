#!/usr/bin/env bash
# Build Go Code, solve SWE-bench Verified instances, and optionally evaluate.
#
# Usage:
#   scripts/run_swebench.sh baseline    # control arm
#   scripts/run_swebench.sh optimized   # treatment arm
#   scripts/run_swebench.sh eval        # official harness on existing predictions
#
# Environment:
#   CONFIG=configs/local.example.json   (or your own config)
#   DATASET=.gocode/swebench_verified.jsonl
#   INSTANCES=django__django-11099      (comma separated; empty = all)
#   LIMIT=1
#   MODEL_NAME=goc-sonnet
#   EVAL=1                              (run official eval after solving)

set -euo pipefail

MODE="${1:-optimized}"
CONFIG="${CONFIG:-configs/local.example.json}"
DATASET="${DATASET:-.gocode/swebench_verified.jsonl}"
INSTANCES="${INSTANCES:-}"
LIMIT="${LIMIT:-0}"
MODEL_NAME="${MODEL_NAME:-goc-sonnet}"
PREDICTIONS="${PREDICTIONS:-.gocode/predictions-${MODE}.jsonl}"
TRACES="${TRACES:-.gocode/traces/${MODE}}"

go build -o bin/goc .

case "$MODE" in
  baseline|optimized)
    if [[ -n "$INSTANCES" ]]; then
      bin/goc swebench \
        -config "$CONFIG" \
        -policy "$MODE" \
        -dataset "$DATASET" \
        -instances "$INSTANCES" \
        -limit "$LIMIT" \
        -predictions "$PREDICTIONS" \
        -traces "$TRACES" \
        -model-name "${MODEL_NAME}-${MODE}" \
        -resume
    else
      bin/goc swebench \
        -config "$CONFIG" \
        -policy "$MODE" \
        -dataset "$DATASET" \
        -limit "$LIMIT" \
        -predictions "$PREDICTIONS" \
        -traces "$TRACES" \
        -model-name "${MODEL_NAME}-${MODE}" \
        -resume
    fi
    bin/goc analyze -traces "$TRACES" -out ".gocode/report-${MODE}.md"
    if [[ "${EVAL:-0}" == "1" ]]; then
      bin/goc eval -config "$CONFIG" -predictions "$PREDICTIONS" \
        -run-id "goc-${MODE}" -report ".gocode/eval-${MODE}.md"
    fi
    ;;
  eval)
    bin/goc eval -config "$CONFIG" -predictions "$PREDICTIONS" \
      -run-id "goc-${MODE}" -report ".gocode/eval-${MODE}.md"
    ;;
  *)
    echo "usage: $0 baseline|optimized|eval" >&2
    exit 2
    ;;
esac
