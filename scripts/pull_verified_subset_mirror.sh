#!/usr/bin/env bash
# Pull the fixed 12-instance subset through a China Docker Hub mirror.
# The mirror image is loaded locally and re-tagged to the canonical
# swebench/... name used by the agent and the official harness.
#
# Usage:
#   MIRROR=docker.1ms.run scripts/pull_verified_subset_mirror.sh
#   MIRROR=hub.rat.dev    scripts/pull_verified_subset_mirror.sh
#   MIRROR=docker.1panel.live scripts/pull_verified_subset_mirror.sh
#
# Resumable: images already present under the canonical name are skipped.
set -euo pipefail

cd "$(dirname "$0")/.."

MIRROR="${MIRROR:-docker.1ms.run}"
CRANE="${CRANE:-$HOME/.local/bin/crane}"
if [[ ! -x "$CRANE" ]]; then
  echo "error: crane not found; install with:" >&2
  echo "  GOBIN=\$HOME/.local/bin go install github.com/google/go-containerregistry/cmd/crane@latest" >&2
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
failed=0

for img in "${IMAGES[@]}"; do
  if docker image inspect "$img" >/dev/null 2>&1; then
    echo "[skip] $img"
    continue
  fi
  src="$MIRROR/$img"
  safe=$(echo "$img" | tr '/:' '__')
  tar=".gocode/images/${safe}.tar"
  echo "[pull] $src"
  if ! "$CRANE" pull --platform linux/amd64 "$src" "$tar"; then
    echo "[fail] $src" >&2
    failed=$((failed + 1))
    rm -f "$tar"
    continue
  fi
  docker load -i "$tar"
  docker tag "$src" "$img"
  rm -f "$tar"
done

echo
echo "== subset images (mirror: $MIRROR) =="
missing=0
for img in "${IMAGES[@]}"; do
  if docker image inspect "$img" >/dev/null 2>&1; then
    printf 'OK   %s\n' "$img"
  else
    echo "MISSING $img"
    missing=$((missing + 1))
  fi
done
if [[ "$missing" -gt 0 ]]; then
  echo "$missing image(s) missing; rerun with another MIRROR or resume" >&2
  exit 1
fi
if [[ "$failed" -gt 0 ]]; then
  echo "warning: $failed pull(s) failed before the final check" >&2
fi
