#!/usr/bin/env bash
# A fixture run killed while it holds the lock leaves the lock behind naming a
# PID that no process has. scripts/lib-lock.sh promises that such a lock does
# not wedge the fixture: a caller takes it over, though only one caller at a
# time may, because a holder and a taker that race would put two callers inside
# the check-then-act the lock serialises. factory.yaml says two fixture scripts
# may start together, so several callers recover the same dead lock at once.
#
# Each round lays down that state -- a lock symlink whose holder is gone -- and
# starts ten callers at once. Every caller must acquire the lock and release it;
# none may exit instead, and no two may be inside the critical section together.
# A caller whose rename of the dead lock fails because another caller got there
# first has to retry, not report a lock it cannot remove by hand: what it would
# name is, by then, the live lock another caller took over.
set -u

here=$(cd "$(dirname "$0")" && pwd)
# A standalone run keeps the full 30 rounds. The gate runs it with
# LOCK_CONTENTION_ROUNDS=10, which is enough to catch the abort this check was
# written for without adding minutes to every run.
rounds=${LOCK_CONTENTION_ROUNDS:-${1:-30}}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cat >"$work/worker.sh" <<WORKER
#!/usr/bin/env bash
set -u
. "$here/lib-lock.sh"
i=\$1
if ! lock_acquire qa-dead-holder 2>>"\$TMPDIR/stderr"; then
  echo "caller \$i (pid \$\$) exited instead of acquiring the lock" >>"\$TMPDIR/fail"
  exit 0
fi
# ln is atomic, so this notices two callers in the critical section at once.
if ! ln -s "\$\$" "\$TMPDIR/crit" 2>/dev/null; then
  echo "caller \$i (pid \$\$) entered while another caller held the lock" >>"\$TMPDIR/violations"
fi
sleep 0.05
rm -f "\$TMPDIR/crit" 2>/dev/null
lock_release
WORKER

fail() {
  echo "FAIL: $*"
  exit 1
}

for round in $(seq 1 "$rounds"); do
  tmp="$work/r$round"
  mkdir -p "$tmp"
  export TMPDIR="$tmp"
  # A holder that is gone: the state a SIGKILL while holding the lock leaves.
  ln -s 99999999 "$tmp/qa-dead-holder.lock"

  for i in $(seq 1 10); do bash "$work/worker.sh" "$i" & done
  wait

  if [ -s "$tmp/violations" ]; then
    cat "$tmp/violations"
    fail "two callers held the lock at once"
  fi
  if [ -s "$tmp/fail" ]; then
    cat "$tmp/fail"
    if [ -s "$tmp/stderr" ]; then
      echo "stderr from the callers:"
      sort -u "$tmp/stderr" | sed 's/^/  /'
    fi
    fail "a caller exited instead of acquiring a lock whose holder is gone (round $round of $rounds)"
  fi
done

echo "ok: every caller acquired and released a lock left by a dead holder, in all $rounds rounds"
