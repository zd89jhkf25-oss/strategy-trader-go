#!/usr/bin/env bash
# publish-check.sh — the gate that must pass before anything is pushed to the
# public repository. It fails on:
#   1. privacy leaks (internal hostnames, IPs, token shapes, admin paths)
#   2. build/test regressions
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0

echo "== privacy scan"
# Real bearer tokens (24+ hex chars after axp_), internal hosts and admin surface.
patterns=(
  'btcaxiom'
  'dpdns'
  'local-host'
  '100\.76\.'
  '100\.64\.'
  'axp_[0-9A-Za-z_-]{20,}'
  'axk_[0-9A-Za-z_-]{8,}'
  'internal@'
  '/v1/admin|/admin/'
  '100\.74\.'
)
for p in "${patterns[@]}"; do
  hits=$(grep -rInE "$p" --exclude-dir=.git --include='*.go' --include='*.md' --include='*.html' --include='*.yaml' --include='*.yml' --include='*.sh' --include='*.json' . \
    | grep -v '^./方案.md' | grep -v 'publish-check.sh' || true)
  if [ -n "$hits" ]; then
    echo "LEAK [$p]:"
    echo "$hits"
    fail=1
  fi
done

echo "== forbidden files"
for f in 方案.md config.yaml strategy-trader.log; do
  if [ -e "$f" ] && git check-ignore -q "$f" 2>/dev/null || [ ! -e "$f" ]; then
    :
  else
    echo "file $f exists and is not gitignored"
    fail=1
  fi
done
if [ -d data ] && ! git check-ignore -q data 2>/dev/null; then
  echo "runtime dir data/ is not ignored"
  fail=1
fi

echo "== build"
go build ./... || fail=1

echo "== vet + fmt"
go vet ./... || fail=1
test -z "$(gofmt -l . | grep -v '^$')" || { gofmt -l .; fail=1; }

echo "== tests"
go test ./... || fail=1

if [ "$fail" -ne 0 ]; then
  echo "RESULT: FAIL — fix the issues above before publishing"
  exit 1
fi
echo "RESULT: PASS — ready to commit and push"
