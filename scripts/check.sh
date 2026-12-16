#!/usr/bin/env bash
# The checks CI's test job runs: gofmt, go vet, every test including the
# ledger's Postgres-backed ones, the manifest tool, and manifest freshness.
#
# Uses CAIRN_TEST_DATABASE_URL when it is set, and otherwise starts a
# throwaway Postgres with scripts/test-postgres.sh (which needs Docker).
set -euo pipefail

cd "$(dirname "$0")/.."

unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  echo "gofmt needed on:"
  echo "$unformatted"
  exit 1
fi

go vet ./...

if [ -z "${CAIRN_TEST_DATABASE_URL:-}" ]; then
  CAIRN_TEST_DATABASE_URL=$(scripts/test-postgres.sh)
fi
export CAIRN_TEST_DATABASE_URL
# Fail, rather than skip, a ledger test that needs a database or a server
# that can prepare transactions.
export CAIRN_REQUIRE_DATABASE=1
# -count=1 disables Go's test cache: the cache key covers the binary and the
# environment, not the database the ledger tests talk to, so a cached pass says
# nothing about the server behind CAIRN_TEST_DATABASE_URL today.
go test -race -count=1 ./...

# The fixture scripts are shell, so no Go test reaches their failure paths:
# without these, a regression shows up as a hung or misconfigured fixture.
# Run every committed shell test in scripts/ -- the *_test.sh beside what they
# cover, and the zzqa[-_]*.sh regressions a QA pass commits, under either
# separator -- so a test added later is part of the gate without editing this
# file. A test exits 77 (the automake skip code) when the host cannot run it at
# all (no Docker daemon, no tmpfs), which is a skip, not a regression: "cannot
# check here" and "this broke" have to stay distinct. Every other non-zero exit
# is a failure, 2 as much as 1: bash returns 2 for a script's syntax error and
# grep returns 2 for a read error, so a broken test must not read as a skip.
# The contention check is the slow one: the gate runs it with a smaller round
# count than a standalone run, which keeps the full thirty.
export LOCK_CONTENTION_ROUNDS=10

seen=" "
for test in scripts/*_test.sh scripts/zzqa[-_]*.sh; do
  # A zzqa_*_test.sh matches both patterns; run it once.
  case $seen in *" $test "*) continue ;; esac
  seen="$seen$test "
  status=0
  bash "$test" || status=$?
  case $status in
  0) ;;
  77) echo "skip: $test (the host cannot run it)" ;;
  *)
    echo "FAIL: $test exited $status" >&2
    exit "$status"
    ;;
  esac
done

go -C cmd/cairn-manifest vet ./...
go -C cmd/cairn-manifest test -count=1 ./...

go -C cmd/cairn-manifest run . -dir ../..
# status, not diff: it also catches a manifest that was never committed.
if [ -n "$(git status --porcelain -- spec.manifest.yaml)" ]; then
  git diff -- spec.manifest.yaml
  msg="spec.manifest.yaml is stale: run 'go -C cmd/cairn-manifest run . -dir ../..' and commit it"
  # In GitHub Actions, an ::error:: line becomes an annotation on the run.
  if [ -n "${GITHUB_ACTIONS:-}" ]; then
    echo "::error::$msg"
  else
    echo "$msg" >&2
  fi
  exit 1
fi
