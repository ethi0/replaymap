#!/usr/bin/env bash
# Releases what is committed on master: checks it, pushes it, waits for CI, tags it and waits until the image
# and the chart of that version can be pulled. The whole process is described in CONTRIBUTING.md, "Releasing".
#
#   scripts/release.sh 0.10.1
#
# Before running: the chart carries the version (version and appVersion in charts/replaymap/Chart.yaml),
# CHANGELOG.md has a dated "## 0.10.1 — YYYY-MM-DD" entry, and all of it is committed.
# Needs go, helm, docker, curl and python3. SKIP_CI_WAIT=1 tags without waiting for CI — for when the GitHub
# API refuses anonymous requests (60 an hour); run the checks of .github/workflows/ci.yml yourself then.
set -euo pipefail

V=${1:?usage: scripts/release.sh VERSION, e.g. 0.10.1}
REPO=ethi0/replaymap
IMAGE=docker.io/ethi0/replaymap
CHART=oci://ghcr.io/ethi0/charts/replaymap
cd "$(dirname "$0")/.."

die() { echo "release: $*" >&2; exit 1; }

[[ $V =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "version $V: expected MAJOR.MINOR.PATCH without a leading v"
[ "$(git branch --show-current)" = master ] || die "not on master"
[ -z "$(git status --porcelain)" ] || die "the working tree has uncommitted changes"
git rev-parse -q --verify "refs/tags/v$V" >/dev/null && die "tag v$V already exists"
grep -qx "version: $V" charts/replaymap/Chart.yaml || die "charts/replaymap/Chart.yaml: version is not $V"
grep -qx "appVersion: \"$V\"" charts/replaymap/Chart.yaml || die "charts/replaymap/Chart.yaml: appVersion is not \"$V\""
grep -Eq "^## $V — [0-9]{4}-[0-9]{2}-[0-9]{2}$" CHANGELOG.md || die "CHANGELOG.md: no dated entry \"## $V — YYYY-MM-DD\""

echo "checks…"
[ -z "$(gofmt -l .)" ] || die "gofmt: $(gofmt -l . | tr '\n' ' ')"
go vet ./...
go test ./... >/dev/null
helm lint --strict charts/replaymap >/dev/null
for c in replaymap.example.yml examples/otel/replaymap.yml examples/prometheus/replaymap.yml examples/prometheus/discover.yml; do
  go run . -config "$c" -check >/dev/null
done

SHA=$(git rev-parse HEAD)
git push -q origin master
echo "pushed ${SHA:0:7}"

if [ -z "${SKIP_CI_WAIT:-}" ]; then
  echo "waiting for CI…"
  result=
  for _ in $(seq 1 30); do
    sleep 20
    result=$(curl -fsS "https://api.github.com/repos/$REPO/actions/runs?head_sha=$SHA&per_page=20" | python3 -I -c '
import json, sys
for r in json.load(sys.stdin).get("workflow_runs", []):
    if r["name"] == "ci" and r["status"] == "completed":
        print(r["conclusion"])
        break') || die "the GitHub API does not answer (rate limit?) — check CI by hand and rerun with SKIP_CI_WAIT=1"
    [ -z "$result" ] || break
  done
  [ "$result" = success ] || die "CI on ${SHA:0:7}: ${result:-no result in 10 minutes}"
  echo "CI is green"
fi

git tag "v$V"
git push -q origin "v$V"
echo "tagged v$V; waiting for the image and the chart…"

# Checked by what can be pulled, anonymously: that is what a user gets.
anon=$(mktemp -d)
trap 'rm -rf "$anon"' EXIT
echo '{}' > "$anon/config.json"
for _ in $(seq 1 45); do
  sleep 20
  if DOCKER_CONFIG=$anon docker manifest inspect "$IMAGE:$V" >/dev/null 2>&1 &&
     HELM_REGISTRY_CONFIG=$anon/config.json helm show chart "$CHART" --version "$V" 2>/dev/null | grep -qx "version: $V"; then
    echo "released: $IMAGE:$V and $CHART $V"
    exit 0
  fi
done
die "v$V is tagged, but the image or the chart did not appear in 15 minutes — look at the release workflow"
