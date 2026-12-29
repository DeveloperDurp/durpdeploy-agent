#!/bin/sh
set -eu
mkdir -p .ci
trap 'cat .ci/image-scan.log' EXIT
: > .ci/image-scan.log
{
# Include all packages so the SBOM can reuse the full vulnerability report.
trivy image --input .ci/agent-candidate --platform linux/amd64 --scanners vuln \
  --list-all-pkgs --format json --output .ci/image-scan.json
trivy convert --format cyclonedx --output .ci/agent-sbom.cdx.json .ci/image-scan.json
# Trivy convert cannot apply --ignore-unfixed. Keep the native blocking filter.
trivy image --input .ci/agent-candidate --platform linux/amd64 --scanners vuln --skip-db-update \
  --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1
} >> .ci/image-scan.log 2>&1
