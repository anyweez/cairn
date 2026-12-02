#!/usr/bin/env bash
# scripts/lib-lock.sh promises that "a caller killed while holding it does not
# wedge the fixture": a lock whose holder is gone is taken over. That promise
# only holds while the lock's name can be created and its link moved aside. When
# it cannot -- TMPDIR points at a path that is not there, something that is not
# a lock sits at the name, or a leftover lock sits in a directory the caller
# cannot write -- retrying cannot help, and a lock_acquire loop with no exit
# would spin forever while the fixture script that called it never returns and
# never says why.
#
# Each case below must end within a few seconds: either lock_acquire acquires
# the lock, or it exits non-zero and says which directory it could not use.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
name=cairn-zzqa-lock
logs=$(mktemp -d)
root=
caller=
code=

cleanup() {
  [ -z "$caller" ] || kill "$caller" 2>/dev/null
  [ -z "$root" ] || chmod 700 "$root" 2>/dev/null
  [ -z "$root" ] || rm -rf "$root"
  rm -rf "$logs"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# acquire_for DIR SECONDS runs lock_acquire with TMPDIR=DIR and returns 0 when
# it exited within SECONDS (its status is left in $code, its stderr in
# $logs/err), or 1 when it was still running and had to be killed.
acquire_for() {
  local dir=$1 secs=$2 tries
  : >"$logs/err"
  TMPDIR=$dir bash -c ". '$here/lib-lock.sh'; lock_acquire $name" \
    >"$logs/out" 2>"$logs/err" &
  caller=$!
  tries=$(( $2 * 10 ))
  while kill -0 "$caller" 2>/dev/null && [ "$tries" -gt 0 ]; do
    sleep 0.1
    tries=$((tries - 1))
  done
  if kill -0 "$caller" 2>/dev/null; then
    kill "$caller" 2>/dev/null
    wait "$caller" 2>/dev/null
    caller=
    return 1
  fi
  wait "$caller"
  code=$?
  caller=
  return 0
}

# A TMPDIR that is not there: ln -s inside it fails with ENOENT, which
# lock_acquire cannot tell apart from "someone else holds the lock".
root=$(mktemp -d)
missing=$root/not-there
acquire_for "$missing" 5 ||
  fail "lock_acquire spun forever when TMPDIR ($missing) does not exist; a fixture script would hang here with nothing printed"
cat "$logs/err"
if [ "$code" -ne 0 ]; then
  grep -q -- "$name.lock" "$logs/err" ||
    fail "lock_acquire exited $code without naming the directory it could not use"
fi
chmod 700 "$root"; rm -rf "$root"; root=

# Something at the lock path that is not a lock -- a regular file or a
# directory left by an older lock protocol -- cannot be created over, and ln
# cannot replace it. It must be reported at once: a fixture run would otherwise
# sit silent retrying a name it can never take.
for what in file directory; do
  root=$(mktemp -d)
  case $what in
    file)
      : >"$root/$name.lock"
      expected="cannot create the lock directory"
      ;;
    directory)
      mkdir "$root/$name.lock"
      expected="a directory is at the lock's name"
      ;;
  esac
  acquire_for "$root" 5 ||
    fail "lock_acquire spun on a $what at $root/$name.lock instead of reporting it"
  cat "$logs/err"
  [ "$code" -ne 0 ] ||
    fail "lock_acquire acquired a lock with a $what at $root/$name.lock"
  grep -q -- "$expected" "$logs/err" ||
    fail "a $what at the lock path was not reported with '$expected'"
  grep -q -- "$name.lock" "$logs/err" ||
    fail "lock_acquire exited $code without naming the directory it could not use"
  rm -rf "$root"; root=
done

# A lock left behind in a directory the caller cannot write: its link cannot be
# moved aside, so the lock can be neither removed nor created.
root=$(mktemp -d)
ln -s 99999999 "$root/$name.lock" # a pid no process has
chmod 500 "$root"
acquire_for "$root" 5 ||
  fail "lock_acquire spun forever on a lock it could not move ($root/$name.lock); a fixture script would hang here after one 'taking it' line"
cat "$logs/err"
if [ "$code" -ne 0 ]; then
  grep -q -- "$name.lock" "$logs/err" ||
    fail "lock_acquire exited $code without naming the directory it could not use"
  [ "$(readlink "$root/$name.lock" 2>/dev/null)" = 99999999 ] ||
    fail "the failed takeover destroyed the lock before reporting"
fi
chmod 700 "$root"; rm -rf "$root"; root=

# A lock naming no PID, in a directory the caller cannot write, must be reported
# at once rather than waited out: no holder is coming to release it.
root=$(mktemp -d)
ln -s not-a-pid "$root/$name.lock"
chmod 500 "$root"
acquire_for "$root" 5 ||
  fail "lock_acquire spun forever on a lock naming no PID that it could not move ($root/$name.lock)"
cat "$logs/err"
if [ "$code" -ne 0 ]; then
  grep -q -- "$name.lock" "$logs/err" ||
    fail "lock_acquire exited $code without naming the directory it could not use"
  [ "$(readlink "$root/$name.lock" 2>/dev/null)" = not-a-pid ] ||
    fail "the failed takeover destroyed the lock before reporting"
fi
chmod 700 "$root"; rm -rf "$root"; root=

echo "ok: lock_acquire ends instead of spinning when its lock directory cannot be created or removed"
