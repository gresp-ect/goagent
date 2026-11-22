#!/usr/bin/env bash
# Pull the prebuilt SWE-bench Verified images for the fixed 12-instance subset.
# Uses client-side `crane`, so it bypasses a broken Docker daemon proxy.
#
# Usage:
#   scripts/pull_verified_subset.sh
#
# Environment:
#   CRANE=/path/to/crane   (default: ~/.local/bin/crane)
#
# The script is resumable: images already present locally are skipped.
set -euo pipefail

cd "$(dirname "$0")/.."

CRANE="${CRANE:-$HOME/.local/bin/crane}"
if [[ ! -x "$CRANE" ]]; then
  cat >&2 <<'EOF'
error: crane not found.
Install it with:
  GOBIN=$HOME/.local/bin go install github.com/google/go-containerregistry/cmd/crane@latest
EOF
  exit 2
fi

IMAGES=(
  "swebench/sweb.eval.x86_64.astropy_1776_astropy-12907:latest"
  "swebench/sweb.eval.x86_64.django_1776_django-16429:latest"
  "swebench/sweb.eval.x86_64.matplotlib_1776_matplotlib-23476:latest"
  "swebench/sweb.eval.x86_64.mwaskom_1776_seaborn-3069:latest"
  "swebench/sweb.eval.x86_64.pallets_1776_flask-5014:latest"
  "swebench/sweb.eval.x86_64.psf_1776_requests-1921:latest"
  "swebench/sweb.eval.x86_64.pydata_1776_xarray-3677:latest"
  "swebench/sweb.eval.x86_64.pylint-dev_1776_pylint-4970:latest"
  "swebench/sweb.eval.x86_64.pytest-dev_1776_pytest-6202:latest"
  "swebench/sweb.eval.x86_64.scikit-learn_1776_scikit-learn-14141:latest"
  "swebench/sweb.eval.x86_64.sphinx-doc_1776_sphinx-8621:latest"
  "swebench/sweb.eval.x86_64.sympy_1776_sympy-22914:latest"
)

mkdir -p .gocode/images

free_kb=$(df -Pk .gocode | awk 'NR==2 {print $4}')
if [[ -n "${free_kb:-}" && "$free_kb" -lt 40000000 ]]; then
  echo "warning: less than ~40GB free under .gocode; 12 images may not fit" >&2
fi

pull_image() {
  local img="$1" tar="$2" attempt
  for attempt in 1 2 3; do
    if "$CRANE" pull --platform linux/amd64 "$img" "$tar"; then
      return 0
    fi
    echo "[retry $attempt/3] $img" >&2
    rm -f "$tar"
    sleep $((attempt * 5))
  done
  return 1
}

failed=0
for img in "${IMAGES[@]}"; do
  if docker image inspect "$img" >/dev/null 2>&1; then
    echo "[skip] $img"
    continue
  fi
  safe=$(echo "$img" | tr '/:' '__')
  tar=".gocode/images/${safe}.tar"
  echo "[pull] $img"
  if ! pull_image "$img" "$tar"; then
    echo "[fail] $img" >&2
    failed=$((failed + 1))
    rm -f "$tar"
    continue
  fi
  docker load -i "$tar"
  rm -f "$tar"
done

echo
echo "== subset images =="
missing=0
for img in "${IMAGES[@]}"; do
  if docker image inspect "$img" >/dev/null 2>&1; then
    size=$(docker image inspect "$img" --format '{{.Size}}')
    printf 'OK   %-70s %s bytes\n' "$img" "$size"
  else
    echo "MISSING $img"
    missing=$((missing + 1))
  fi
done
if [[ "$missing" -gt 0 ]]; then
  echo "$missing image(s) missing; rerun the script to resume" >&2
  if [[ "$failed" -gt 0 ]]; then
    echo "tip: try the proxy path: bash scripts/pull_verified_subset_proxy.sh" >&2
    echo "     or a mirror: MIRROR=docker.1ms.run bash scripts/pull_verified_subset_mirror.sh" >&2
  fi
  exit 1
fi
