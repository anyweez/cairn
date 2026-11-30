#!/usr/bin/env bash
# qa: a lock that records no PID is taken over once it has stayed empty for more
# than a minute, which is the window between a holder's mkdir and its recording
# itself. The age a caller accumulates belongs to the directory it watched. If
# it survives the takeover, the next lock created at the same name inherits it:
# the caller sees that lock empty -- its holder is in the mkdir-to-PID window --
# treats it as the minute-old one it already removed, and takes the live lock
# over at once. The name is then free, the caller creates its own lock, and both
# callers are inside the section the lock exists to serialise.
#
# This holds the interleaving open instead of racing for it. The caller's clock
# is shimmed so the empty lock ages past the minute without waiting, and its
# rename of that lock is held while a second caller takes the name and sits in
# the mkdir-to-PID window. scripts/lib-lock.sh runs unmodified; only the
# caller's PATH is shimmed. It passes once the age is tied to the directory it
# was recorded against: the caller must watch the new lock for a full window
# before it can take it over, so the second caller's lock is left alone.
#
# Needs bash and the standard utilities only; no Docker, database or network.
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
real_date=$(command -v date) || { echo "no date on PATH" >&2; exit 2; }
real_mv=$(command -v mv) || { echo "no mv on PATH" >&2; exit 2; }

tmp=$(mktemp -d)
name=zzqa-lock-age-$$
lock=$tmp/$name.lock
caller=

cleanup() {
  [ -z "$caller" ] || kill "$caller" 2>/dev/null || true
  rm -rf "$tmp"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

mkdir -p "$tmp/bin"

# The caller's clock: the first read is the moment it finds the lock empty, and
# every read after that is a minute later, so the empty lock is stale.
cat >"$tmp/bin/date" <<SHIM
#!/usr/bin/env bash
case \${1:-} in
  +%s) ;;
  *) exec "$real_date" "\$@" ;;
esac
n=0
[ -f "$tmp/calls" ] && n=\$(cat "$tmp/calls")
n=\$((n + 1))
printf '%s\n' "\$n" >"$tmp/calls"
if [ "\$n" -le 1 ]; then
  printf '%s\n' 1000000
else
  printf '%s\n' 1000061
fi
SHIM
chmod +x "$tmp/bin/date"

# Hold the caller just after it renames the empty lock it is taking over. The
# name is free at that point, which is when a second caller would take it.
cat >"$tmp/bin/mv" <<SHIM
#!/usr/bin/env bash
"$real_mv" "\$@"
status=\$?
if [ "\${1:-}" = "$lock" ] && [ ! -e "$tmp/renamed" ]; then
  : >"$tmp/renamed"
  sleep 0.5
fi
exit \$status
SHIM
chmod +x "$tmp/bin/mv"

# The empty lock, as a holder killed between mkdir and recording itself leaves
# it. It is nobody's: the caller ages it, takes it over, and the second caller
# takes the name that leaves free.
mkdir "$lock"

# The caller runs the fixture scripts' way, under set -e, so a lock_acquire that
# returns non-zero ends it. It reports what it did so the check can tell an
# acquisition from a lock taken over while it worked.
TMPDIR="$tmp" PATH="$tmp/bin:$PATH" bash -c '
  set -euo pipefail
  . "$1"
  lock_acquire "$2"
  : >"$3/acquired"
  lock_release
  : >"$3/released"
' _ "$here/lib-lock.sh" "$name" "$tmp" >"$tmp/caller.log" 2>&1 &
caller=$!

# Wait for the caller's takeover of the empty lock to free the name.
for _ in $(seq 1 100); do
  [ -e "$tmp/renamed" ] && break
  sleep 0.05
done
[ -e "$tmp/renamed" ] || {
  cat "$tmp/caller.log" >&2
  fail "the caller never took the empty lock over, so this check proves nothing"
}

# A second caller takes the name and is between mkdir and recording itself,
# which is the window the age exists to wait out. mkdir is atomic, so this fails
# if the first caller got there first, and then the interleaving was missed
# rather than the lock being right.
mkdir "$lock" || fail "the caller did not leave the name free after taking the old lock over"
held=$(ls -di "$lock")

# The first caller has had time to inspect this lock while it is still empty. A
# caller that carries the old age over moves it aside and takes the name for
# itself; one that does not waits for this holder to record itself.
sleep 2
if [ "$(ls -di "$lock" 2>/dev/null)" != "$held" ] || [ -e "$lock/pid" ]; then
  [ -s "$tmp/caller.log" ] && cat "$tmp/caller.log" >&2
  fail "the caller reused the age of a lock it had already taken over: it moved a live lock aside, so two callers can hold the lock at once"
fi

# The second caller records itself, as it would a moment after its mkdir.
printf '%s\n' "$$" >"$lock/pid"
printf '%s\n' "$(date +%s)" >"$lock/at"
sleep 0.5
if [ "$(cat "$lock/pid" 2>/dev/null)" != "$$" ]; then
  [ -s "$tmp/caller.log" ] && cat "$tmp/caller.log" >&2
  fail "the caller took over a live lock: it did not wait for the holder to release it"
fi

# The second caller finishes, and the first must then acquire the lock and
# release it, rather than exit or wedge on the age it was told to forget.
rm -rf "$lock"
for _ in $(seq 1 200); do
  [ -e "$tmp/released" ] && break
  sleep 0.1
done
if [ ! -e "$tmp/released" ]; then
  cat "$tmp/caller.log" >&2
  fail "the caller did not acquire and release the lock after the holder released it"
fi
[ -d "$lock" ] && fail "the acquired lock was not released on exit"

echo "ok: a caller does not take over a new lock on the age of the one it removed"
