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
go test -race ./...

# The fixture scripts' lock library is shell, so no Go test reaches its
# failure paths: without these, a regression shows up as a hung fixture. The
# contention check is the slow one, so the gate runs it with a smaller round
# count; a standalone run keeps the full 30.
bash scripts/lib-lock_test.sh
bash scripts/zzqa_lock_acquire_ends_when_its_directory_is_unusable_test.sh
bash scripts/zzqa_lock_acquire_succeeds_once_the_holder_releases_test.sh
LOCK_CONTENTION_ROUNDS=10 bash scripts/zzqa_lock_acquire_recovers_a_dead_claim_under_contention_test.sh
bash scripts/zzqa_lock_does_not_reuse_a_taken_over_lock_age_test.sh
bash scripts/zzqa_lock_takeover_does_not_take_a_live_lock_test.sh
bash scripts/zzqa_lock_with_a_reused_pid_does_not_wedge_the_fixture_test.sh

go -C cmd/cairn-manifest vet ./...
go -C cmd/cairn-manifest test ./...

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
