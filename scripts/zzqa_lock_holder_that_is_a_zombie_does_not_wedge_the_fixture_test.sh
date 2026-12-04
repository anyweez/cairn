#!/usr/bin/env bash
# zzqa: a fixture lock whose recorded PID names a process that has exited but
# has not been reaped -- a zombie -- is never taken over, so every fixture
# script and scripts/check.sh after it waits forever with no message.
#
# scripts/lib-lock.sh promises that "a caller killed while holding the lock
# does not wedge the fixture": a lock whose PID is gone, or whose PID a later
# process was given, is taken over. A SIGKILLed holder is neither, for as long
# as its parent has not reaped it: the process is dead, it can never release
# the lock, but kill -0 and ps both still answer for its PID, so
# _lock_process_alive calls it a live holder and lock_acquire polls it for
# ever. The PID-reuse check does not fire either, because the zombie started
# before the lock was taken, which is what makes it read as the holder.
#
# This lays that state down exactly: a parent that forks a child which exits
# and never reaps it, and a lock symlink naming that child, taken after the
# child started. It fails while lock_acquire waits on the zombie, and passes
# once it takes the lock over as it does for any holder that cannot release it.
# The second half keeps a live holder's lock: a fix must not take a lock from
# a process that is still running.
#
# Needs only bash, python3 (to leave a child unreaped) and the standard
# utilities; no Docker, database or network. Exits 77 where a zombie cannot be
# produced at all.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
name=zzqa-zombie-$$
lock=$tmp/$name.lock
name_live=zzqa-zombie-live-$$
lock_live=$tmp/$name_live.lock
parent=
live=
waiter=

cleanup() {
  [ -z "$waiter" ] || kill "$waiter" 2>/dev/null
  [ -z "$live" ] || kill "$live" 2>/dev/null
  # The parent reaps the zombie on SIGTERM, so the state under test is gone
  # rather than left to init, and nothing is left running.
  if [ -n "$parent" ]; then
    kill -TERM "$parent" 2>/dev/null
    wait "$parent" 2>/dev/null
  fi
  rm -rf "$tmp"
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# wait_for_exit PID SECONDS succeeds only when PID is gone within SECONDS.
wait_for_exit() {
  local pid=$1 tries=$(( $2 * 10 ))
  while kill -0 "$pid" 2>/dev/null && [ "$tries" -gt 0 ]; do
    sleep 0.1
    tries=$((tries - 1))
  done
  ! kill -0 "$pid" 2>/dev/null
}

command -v python3 >/dev/null 2>&1 ||
  { echo "skip: no python3 to leave a child process unreaped" >&2; exit 77; }

# A parent that forks a child which exits at once and then sleeps without
# waiting for it: the child stays a zombie for as long as the parent lives,
# and longer than this check needs. SIGTERM reaps it, so a normal exit leaves
# no zombie behind.
python3 -c '
import os, signal, sys, time
pid = os.fork()
if pid == 0:
    os._exit(0)
print(pid, flush=True)
def done(*_):
    try:
        os.waitpid(pid, 0)
    except ChildProcessError:
        pass
    sys.exit(0)
signal.signal(signal.SIGTERM, done)
time.sleep(120)
done()
' >"$tmp/zombie.pid" &
parent=$!
for _ in $(seq 1 100); do
  [ -s "$tmp/zombie.pid" ] && break
  sleep 0.05
done
zombie=$(cat "$tmp/zombie.pid" 2>/dev/null || true)
case ${zombie:-} in
'' | *[!0-9]*) fail "could not produce a child process's PID" ;;
esac
[ "$(ps -o stat= -p "$zombie" 2>/dev/null | tr -d '[:space:]')" = Z ] ||
  { echo "skip: a forked-but-unreaped child is not a zombie on this host" >&2; exit 77; }
echo "zombie holder: PID $zombie is $(ps -o stat= -p "$zombie" | tr -d '[:space:]')"

# The holder took the lock after it started, so the lock is younger than the
# process its PID names: the PID-reuse check must not be what takes this lock.
sleep 3
ln -s "$zombie" "$lock"

TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name; printf 'acquired\n'" \
  >"$tmp/out" 2>&1 &
waiter=$!

# A takeover of a lock no live process holds happens at once; five seconds is
# far longer than that.
if ! wait_for_exit "$waiter" 5; then
  kill "$waiter" 2>/dev/null
  wait "$waiter" 2>/dev/null
  fail "lock_acquire never took over the lock: its recorded PID ($zombie) is a zombie," \
    "which cannot release it, and no fixture script would ever get past it"
fi
if ! wait "$waiter"; then
  fail "lock_acquire exited non-zero on the zombie's lock: $(cat "$tmp/out")"
fi
grep -qx acquired "$tmp/out" ||
  fail "lock_acquire did not acquire the zombie's lock: $(cat "$tmp/out")"
echo "ok: the zombie's lock was taken over"

# The other half: a live process keeps the lock however long it takes. Without
# this, a "fix" that ignores a recorded PID entirely would pass the check
# above and let two callers into the check-then-act the lock exists for.
sleep 300 &
live=$!
ln -s "$live" "$lock_live"

TMPDIR=$tmp bash -c ". '$here/lib-lock.sh'; lock_acquire $name_live; printf 'acquired\n'" \
  >"$tmp/live-out" 2>&1 &
waiter=$!
for _ in $(seq 1 20); do
  kill -0 "$waiter" 2>/dev/null || break
  sleep 0.1
done
if ! kill -0 "$waiter" 2>/dev/null; then
  wait "$waiter" 2>/dev/null
  fail "lock_acquire took the lock from live holder $live: $(cat "$tmp/live-out")"
fi
kill "$waiter" 2>/dev/null
wait "$waiter" 2>/dev/null
waiter=
[ "$(readlink "$lock_live" 2>/dev/null)" = "$live" ] ||
  fail "the live holder's lock was replaced"
echo "ok: a live holder still keeps the lock"

echo "PASS: a lock whose recorded PID is a zombie does not wedge the fixture"
