#!/usr/bin/env bash
# Checks scripts/lib-lock.sh hands a lock over when its holder is gone, and
# does not hand it over while the holder is alive. A first-time `docker pull`
# inside `docker run` can hold the lock for more than a minute, so a caller let
# in at that point races the same container name the lock exists to protect.
# It also checks that a caller whose lock was taken over while it worked does
# not delete the new holder's lock when it releases.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
name=cairn-lock-test
lock=$tmp/$name.lock
holder=
old_holder=
reused=

cleanup() {
  [ -z "$holder" ] || kill "$holder" 2>/dev/null || true
  [ -z "$old_holder" ] || kill "$old_holder" 2>/dev/null || true
  [ -z "$reused" ] || kill "$reused" 2>/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# wait_for PID SECONDS succeeds only when PID exits within SECONDS.
wait_for() {
  local pid=$1 tries=$(( $2 * 10 ))
  while kill -0 "$pid" 2>/dev/null && [ "$tries" -gt 0 ]; do
    sleep 0.1
    tries=$((tries - 1))
  done
  ! kill -0 "$pid" 2>/dev/null
}

# is_lock NAME succeeds while NAME is a lock: a symlink naming a PID.
is_lock() { [ -L "$1" ]; }

# A live holder keeps the lock, however long it takes: its PID is alive, and
# it took the lock after it started, as every holder does. A first-time
# `docker pull` inside `docker run` can keep it that way for more than a
# minute, so no age of its own takes the lock from it.
sleep 30 &
holder=$!
ln -s "$holder" "$lock"

TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name" >/dev/null 2>&1 &
waiter=$!
sleep 2
if ! kill -0 "$waiter" 2>/dev/null; then
  wait "$waiter"
  fail "took the lock from live holder $holder (caller exited $?)"
fi
kill "$waiter" 2>/dev/null
wait "$waiter" 2>/dev/null
[ "$(readlink "$lock" 2>/dev/null)" = "$holder" ] ||
  fail "the live holder's lock was replaced"

# A PID is only unique while its process lives. A holder killed while holding
# the lock leaves its number behind, the kernel hands it to an unrelated
# process, and `kill -0` says that process is alive -- so a lock carrying a
# number that started long after the lock was taken is not held by anybody and
# must be taken over at once, or every later fixture run waits forever. The
# link's modification time is when the lock was taken.
sleep 30 &
reused=$!
rm -f "$lock"
ln -s "$reused" "$lock"
# The lock was taken long before the process that now carries its PID started.
touch -h -t 197001010000.00 "$lock"
TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name" >/dev/null 2>&1 &
acquirer=$!
wait_for "$acquirer" 5 || {
  kill "$acquirer" 2>/dev/null
  fail "a lock whose recorded PID had been reused was never taken over"
}
wait "$acquirer" || fail "the caller exited non-zero after taking over a reused PID's lock"
is_lock "$lock" && fail "the caller did not release the lock"
kill "$reused" 2>/dev/null
wait "$reused" 2>/dev/null
reused=

# A holder whose PID is gone is taken over at once. The PID is beyond any
# pid_max, so it cannot belong to a running process.
dead=99999999
rm -f "$lock"
ln -s "$dead" "$lock"

TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name" >/dev/null 2>&1 &
acquirer=$!
wait_for "$acquirer" 5 || { kill "$acquirer" 2>/dev/null; fail "a dead holder's lock was never taken over"; }
wait "$acquirer" || fail "the caller exited non-zero after taking over a dead holder's lock"
is_lock "$lock" && fail "the caller did not release the lock"

# A symlink that names no PID names nobody: it is a lock nothing holds, and it
# must be taken over rather than reported as one to remove by hand.
rm -f "$lock"
ln -s "not-a-pid" "$lock"

TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name" >/dev/null 2>&1 &
acquirer=$!
wait_for "$acquirer" 5 || { kill "$acquirer" 2>/dev/null; fail "a lock naming no PID was never taken over"; }
wait "$acquirer" || fail "the caller exited non-zero after taking over a lock naming no PID"
is_lock "$lock" && fail "the caller did not release the lock"

echo "ok: a live holder keeps the lock, a gone or reused one is taken over, and a link naming no PID is not a holder"

# A lock taken over while its holder is still working belongs to its new
# holder. The old holder's release must remove the link it created, not
# whatever the name holds when it is called.
taken=$tmp/$name-taken.lock
new_pid=$$ # this test's own PID, alive for as long as it matters
cat >"$tmp/taken.sh" <<EOF
. '$here/lib-lock.sh'
lock_acquire $name-taken
: >"$tmp/taken-acquired"
while [ ! -e "$tmp/taken-released" ]; do sleep 0.05; done
lock_release
EOF
TMPDIR=$tmp bash "$tmp/taken.sh" &
old_holder=$!
for _ in $(seq 1 50); do
  [ -e "$tmp/taken-acquired" ] && break
  sleep 0.1
done
[ -e "$tmp/taken-acquired" ] || { kill "$old_holder" 2>/dev/null; fail "the caller never took the lock"; }
mv "$taken" "$taken.stale"
ln -s "$new_pid" "$taken"
: >"$tmp/taken-released"
wait "$old_holder" 2>/dev/null
old_holder=
[ "$(readlink "$taken" 2>/dev/null)" = "$new_pid" ] ||
  fail "a caller whose lock was taken over deleted the new holder's lock"

echo "ok: a taken-over caller's release leaves the new holder's lock alone"

# A release must remove its own link wherever a takeover has parked it. A
# takeover renames the lock aside before it has finished deciding, so the name
# can already point at another caller's lock while this caller's link sits at
# $dir.stale.<taker>; leaving it there would let the takeover put back a lock
# nobody holds.
parked=$tmp/$name-parked.lock
TMPDIR=$tmp bash -c '
  . "$1"
  ln -s "$$" "$2"
  ln -s "$$" "$2.stale.777"
  _lock_dir=$2
  _lock_held=1
  lock_release
' _ "$here/lib-lock.sh" "$parked"
[ -L "$parked" ] && fail "a release left its own lock at the name"
[ -L "$parked.stale.777" ] && fail "a release left its own link where a takeover had parked it"

echo "ok: a release removes its own link even when a takeover has moved it aside"

# A directory at the lock's name is what a lock left by the mkdir-based version
# of this library looks like: ln writes *inside* it instead of failing, so the
# name can never become this caller's lock. The report has to say to remove it,
# or a person is sent looking for a lock this caller cannot create over.
leftover=$tmp/$name-leftover.lock
mkdir "$leftover"
err=$tmp/leftover.err
TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name-leftover" >/dev/null 2>"$err" &
acquirer=$!
wait_for "$acquirer" 5 || {
  kill "$acquirer" 2>/dev/null
  fail "a directory at the lock's name was not reported promptly"
}
if wait "$acquirer"; then
  fail "a directory at the lock's name was taken for a lock"
fi
grep -q "remove it by hand" "$err" ||
  fail "a directory at the lock's name was not reported as one to remove by hand: $(cat "$err")"
[ -d "$leftover" ] || fail "a directory at the lock's name was removed instead of reported"
rm -rf "$leftover"

echo "ok: a directory left at the lock's name is reported for a person to remove"
