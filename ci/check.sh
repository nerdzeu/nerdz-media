#!/usr/bin/env bash
# The checks the CI runs, also runnable locally (needs Docker). Exits non-zero on the first failure.
#
#   ci/check.sh
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

step() { printf '\n\033[1;32m==> %s\033[0m\n' "$*"; }

step "Dockerfile: hadolint (errors)"
docker run --rm -i hadolint/hadolint:v2.17.0 hadolint --failure-threshold error - < Dockerfile
echo "ok"

step "ci/*.sh: shellcheck"
docker run --rm -v "$PWD:/mnt:ro" -w /mnt koalaman/shellcheck:v0.12.0 ci/*.sh
echo "ok"

# Dockerfile best practices, without building (images are built only on release)
step "Dockerfile: trivy config"
ci/trivy-config.sh
