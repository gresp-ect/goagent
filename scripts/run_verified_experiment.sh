#!/usr/bin/env bash
# Run one SWE-bench Verified instance through both policy arms, then invoke the
# official harness on both prediction files and write a comparison report.
#
# Usage:
#   scripts/run_verified_experiment.sh [instance_id]
#
# Environment:
#   DATASET  JSONL exported from SWE-bench/SWE-bench_Verified
#   CONFIG   config JSON (default: configs/swebench-deepseek.example.json)
#   NAME     experiment name (default: verified-<instance>-<timestamp>)
#   PY       official-harness python (default: ~/.swebench-venv/bin/python)
#
# Requires: git, Go, Docker daemon, docker CLI, the swebench Python package.
set -euo pipefail

cd "$(dirname "$0")/.."

INSTANCE="${1:-pallets__flask-5014}"
DATASET="${DATASET:-.gocode/swebench_verified_v5.jsonl}"
CONFIG="${CONFIG:-configs/swebench-deepseek.example.json}"
NAME="${NAME:-verified-${INSTANCE}-$(date +%Y%m%d-%H%M%S)}"
PY="${PY:-$HOME/.swebench-venv/bin/python}"
export PATH="$HOME/.local/bin:$PATH"

if [[ ! -f "$DATASET" ]]; then
  echo "error: dataset $DATASET not found. Run:" >&2
  echo "  python3 scripts/fetch_swebench.py --dataset SWE-bench/SWE-bench_Verified --out $DATASET" >&2
  exit 2
fi

IMAGE=$(python3 -I - "$DATASET" "$INSTANCE" <<'PY'
import json, sys
path, wanted = sys.argv[1], sys.argv[2]
for line in open(path, encoding="utf-8"):
    row = json.loads(line)
    if row.get("instance_id") == wanted:
        image = row.get("image") or ""
        if not image:
            raise SystemExit("instance has no image field; export with SWE-bench/SWE-bench_Verified")
        print(image)
        raise SystemExit(0)
raise SystemExit(f"instance {wanted} not found in {path}")
PY
)

echo "instance : $INSTANCE"
echo "image    : $IMAGE"
echo "dataset  : $DATASET"
echo "config   : $CONFIG"
echo "harness  : $PY"

if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
  echo "pulling $IMAGE ..."
  docker pull "$IMAGE"
fi

go build -o bin/goc .
./bin/goc validate -config "$CONFIG"

"$PY" -c "import swebench" >/dev/null

./bin/goc experiment \
  -config "$CONFIG" \
  -dataset "$DATASET" \
  -instances "$INSTANCE" \
  -name "$NAME" \
  -eval

echo
echo "report: .gocode/experiments/$NAME/experiment-report.md"
