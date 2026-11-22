#!/usr/bin/env bash
# Pull the fixed 12-instance subset through the Windows HTTP proxy.
#
# This is the fastest path measured on this machine (~11 MB/s): the Windows
# crane.exe downloads through Clash at 127.0.0.1:7897, then WSL loads the tar.
# It does not use the Docker daemon for network access, so a broken daemon
# proxy does not matter.
#
# Usage:
#   scripts/pull_verified_subset_proxy.sh
#
# Override the proxy with:
#   PROXY=http://127.0.0.1:7897 scripts/pull_verified_subset_proxy.sh
set -euo pipefail

cd "$(dirname "$0")/.."
ROOT="$(pwd)"
WIN_ROOT="$(wslpath -w "$ROOT")"
PROXY="${PROXY:-http://127.0.0.1:7897}"
CRANE_WIN="$ROOT/.gocode/crane.exe"

if [[ ! -f "$CRANE_WIN" ]]; then
  echo "[setup] downloading crane.exe through $PROXY"
  curl.exe -x "$PROXY" -L --fail \
    -o .gocode/crane-win.tar.gz \
    https://github.com/google/go-containerregistry/releases/download/v0.22.1/go-containerregistry_Windows_x86_64.tar.gz
  tar -xzf .gocode/crane-win.tar.gz -C .gocode
  rm -f .gocode/crane-win.tar.gz
fi
CRANE_WIN_PS="$(wslpath -w "$CRANE_WIN")"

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

for img in "${IMAGES[@]}"; do
  if docker image inspect "$img" >/dev/null 2>&1; then
    echo "[skip] $img"
    continue
  fi
  safe=$(echo "$img" | tr '/:' '__')
  tar_rel=".gocode/images/${safe}.tar"
  tar_win="${WIN_ROOT}\\.gocode\\images\\${safe}.tar"
  echo "[pull] $img"
  powershell.exe -NoProfile -Command \
    "\$env:HTTP_PROXY='${PROXY}'; \$env:HTTPS_PROXY='${PROXY}'; & '${CRANE_WIN_PS}' pull --platform linux/amd64 '${img}' '${tar_win}'"
  docker load -i "$tar_rel"
  rm -f "$tar_rel"
done

echo
echo "== subset images =="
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
  echo "$missing image(s) missing; rerun the script to resume" >&2
  exit 1
fi
