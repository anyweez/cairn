#!/usr/bin/env bash
# scripts/lib-lock.sh promises that the build scripts "need nothing beyond what
# macOS and Linux both ship", and ci.yml calls scripts/check.sh "the local
# pre-push check". Three tests the gate runs call `timeout`, which macOS does
# not ship (the repository says so itself: t2829 records that
# scripts/qa-test-postgres-reuse-port.sh "calls `timeout`, which macOS does not
# ship, so it always reports FAIL locally"):
#
#   scripts/container-host-port_test.sh
#   scripts/zzqa_test_postgres_port_zero_url_connects.sh
#   scripts/zzqa_pgbouncer_port_zero_url_connects.sh
#
# Where `timeout` is not installed, the TCP probe those tests use never runs:
# `if timeout 1 bash -c ...` is simply false. The first one then fails the gate
# after sixty retries with "nothing accepts a connection on 127.0.0.1:<port>,
# the port Docker chose", and the other two fail with a message that
# contradicts the line above it ("container publishes: 127.0.0.1:<port>" then
# "nothing is listening on <port>").
#
# This runs those tests with a PATH that has no `timeout` in it, the way a
# macOS checkout does, and fails while they still need it. It needs no tool
# macOS lacks itself: it shadows every PATH entry with a directory of symlinks
# to the same commands, and leaves `timeout` out.
set -euo pipefail
cd "$(dirname "$0")/.."
. scripts/lib-test.sh
require_docker "the gate-without-timeout test"

farm=$(mktemp -d)
trap 'rm -rf "$farm"' EXIT

# One shadow directory per PATH entry, in the same order, holding a symlink to
# every command except `timeout`. So a command resolves where it did before,
# and `timeout` resolves nowhere.
newpath=
i=0
IFS=: read -r -a dirs <<<"$PATH"
for dir in "${dirs[@]}"; do
  [ -d "$dir" ] || continue
  i=$((i + 1))
  slot="$farm/$i"
  mkdir "$slot"
  for entry in "$dir"/*; do
    name=${entry##*/}
    [ "$name" = timeout ] && continue
    [ -e "$entry" ] || continue
    ln -s "$entry" "$slot/$name" 2>/dev/null || true
  done
  newpath=${newpath:+$newpath:}$slot
done

if env PATH="$newpath" bash -c 'command -v timeout' >/dev/null 2>&1; then
  echo "FAIL: the reproduction could not take timeout out of PATH" >&2
  exit 1
fi

tests=(
  scripts/container-host-port_test.sh
  scripts/zzqa_test_postgres_port_zero_url_connects.sh
  scripts/zzqa_pgbouncer_port_zero_url_connects.sh
)
failed=0
for test in "${tests[@]}"; do
  if out=$(env PATH="$newpath" bash "$test" 2>&1); then
    echo "ok: $test passes where timeout is not installed"
    continue
  fi
  echo "FAIL: $test needs the GNU timeout command, which macOS does not ship:" >&2
  printf '%s\n' "$out" | tail -4 >&2
  failed=1
done
if [ "$failed" -ne 0 ]; then
  exit 1
fi
echo "ok: the gate's fixture tests run where only the tools macOS ships are installed"
