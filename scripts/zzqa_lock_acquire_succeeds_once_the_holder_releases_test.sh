#!/usr/bin/env bash
# qa: two invocations of a fixture script that start together are documented to
# both succeed — "The fixture is safe to call concurrently" in factory.yaml, and
# scripts/test-postgres-race.sh drives it. The lock that makes the check-then-act
# safe serialises them, but a caller that reads the lock just after the holder
# released it must not read that as a lock it cannot remove:
#
#   lock /tmp/cairn-test-postgres.lock: cannot remove the stale lock directory;
#   remove it by hand
#
# That returns 1, so one of the two fixture runs aborts — with an instruction to
# remove a lock that has already been removed. The window is small but real:
# scripts/qa-test-pgbouncer-race.sh failed on round 5 of 5 twice on the tree that
# raised this, and pass-the-holder-its-pid traces showed the lock released
# between the test for it and the read of its holder.
#
# This test holds that window open deliberately rather than racing for it: the
# acquiring caller's `readlink` waits until the live holder has released the
# lock, which is what the untraced race does when its timing lands that way. The
# real scripts/lib-lock.sh runs unmodified; only the acquirer's PATH is shimmed.
#
# It passes once a caller that finds the lock released mid-check acquires it,
# which is what happens on any later iteration of the loop: ln succeeds.
#
# Needs a sticky lock parent, which is the default: TMPDIR is unset, so the lock
# is /tmp/<name>.lock and /tmp is world-writable with the sticky bit, as it is on
# Linux and macOS. A caller cannot move an entry it does not own out of such a
# parent, which is why a stale lock there that belongs to another user is
# reported rather than retried.
#
# Exits 77 (the automake skip code) when the host cannot run the check at all --
# no readlink, no sticky lock parent, or a holder that never took the lock -- so
# the gate reports a skip; a real regression exits 1.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
real_readlink=$(command -v readlink) || { echo "no readlink on PATH" >&2; exit 77; }

# The default lock parent, the one the fixture scripts use when TMPDIR is unset.
if [ -n "${TMPDIR:-}" ] || [ ! -d /tmp ] || [ ! -k /tmp ]; then
  echo "this check needs the default sticky lock parent /tmp; TMPDIR=${TMPDIR:-<unset>}" >&2
  exit 77
fi

tmp=$(mktemp -d)
name=zzqa-lock-released-$$
lock=/tmp/$name.lock
holder=
shim=

cleanup() {
  [ -z "$holder" ] || kill "$holder" 2>/dev/null || true
  rm -rf "$lock" "$tmp"
}
trap cleanup EXIT

# The acquirer's readlink waits for the holder to release the lock first, so the
# read of the lock's target is the one that lands after the release. Everything
# else is exec'd through to the real readlink.
mkdir -p "$tmp/bin"
cat >"$tmp/bin/readlink" <<'SHIM'
#!/usr/bin/env bash
case ${1:-} in
  *.lock)
    for _ in $(seq 1 200); do
      [ -L "$1" ] || break
      sleep 0.05
    done
    ;;
esac
exec "$REAL_READLINK" "$@"
SHIM
chmod +x "$tmp/bin/readlink"

# A live holder, released in the middle of the acquirer's check: it holds the
# lock with its own PID as the link's target, then removes the link as
# lock_release does, 0.5s in.
bash -c 'd=$1; ln -s "$$" "$d" || exit 1; sleep 0.5; rm -f "$d"' _ "$lock" &
holder=$!
for _ in $(seq 1 100); do
  [ -L "$lock" ] && break
  sleep 0.02
done
if [ ! -L "$lock" ]; then
  echo "the holder never took the lock, so this check proves nothing" >&2
  exit 77
fi

acquirer_log=$tmp/acquirer.log
# The fixture scripts run with set -euo pipefail, so a lock_acquire that returns
# non-zero ends the script; the acquirer is run the same way.
PATH="$tmp/bin:$PATH" REAL_READLINK="$real_readlink" \
  bash -c 'set -euo pipefail; . "$1"; lock_acquire "$2"; echo acquired' _ "$here/lib-lock.sh" "$name" \
  >"$acquirer_log" 2>&1
status=$?
wait "$holder" 2>/dev/null
holder=

if [ "$status" -ne 0 ]; then
  sed 's/^/  /' "$acquirer_log" >&2
  cat >&2 <<'MSG'
FAIL: a caller that found the lock released while it was checking it returned
      non-zero, so one of two concurrent fixture runs aborts. Nothing is left to
      remove by hand, and the next run of the same script would not see the lock
      either.
MSG
  exit 1
fi
grep -qx acquired "$acquirer_log" ||
  { echo "FAIL: the caller did not acquire the lock:" >&2; sed 's/^/  /' "$acquirer_log" >&2; exit 1; }
if [ -L "$lock" ] || [ -e "$lock" ]; then
  echo "FAIL: the acquired lock was not released on exit" >&2
  exit 1
fi

echo "ok: a caller acquires the lock when the holder releases it mid-check"
