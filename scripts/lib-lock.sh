#!/usr/bin/env bash
# A rendezvous lock for the fixture scripts. Each of them checks for a container
# and then creates it, which is a check-then-act: two callers that start
# together both see none, both run docker under the same name, and Docker fails
# one of them with a name conflict instead of letting it reuse the other's
# container. Serialise that with a lock, so exactly one caller is inside the
# check and the creation at a time.
#
# The lock is a symlink under ${TMPDIR:-/tmp} whose target is the holder's PID:
# symlink(2) fails when the name exists, so ln -s both takes the lock and
# records who holds it in one step, and it needs nothing beyond what macOS and
# Linux both ship. flock is util-linux-only and is not on a default macOS PATH,
# which would make every one of these scripts exit 127 there.
#
#   . scripts/lib-lock.sh
#   lock_acquire cairn-test-postgres
#   ...the check-then-act...
#   lock_release
#
# A lock that exists always names its holder, so there is no window in which a
# caller has the name but no PID to read: a caller that finds the name taken
# reads whose it is, and a caller that finds the name free takes it. A caller
# killed while holding the lock does not wedge the fixture: a lock whose PID is
# gone is taken over, and so is one whose PID a later process was given, which
# `kill -0` alone would keep alive forever (see _lock_pid_reused). An exited
# holder its parent has not reaped is taken over too: a zombie answers both
# `kill -0` and `ps`, so _lock_process_alive reads its state rather than its
# existence. A recorded
# PID that is still alive keeps the lock however long it takes -- a first-time
# `docker pull` inside `docker run` can exceed a minute.
# A caller whose read straddles a release sees no link: it retries and acquires,
# rather than reporting a stale lock that is not there.
# An EXIT trap releases the lock when the critical section fails or the script
# is interrupted.
#
# A takeover moves the link aside with one rename and then reads the target of
# the link that moved: rename is atomic, so of several callers that found the
# same stale lock only one moves it, and a link that does not name the PID this
# caller judged stale was recorded in between and goes back to the name. A lock
# left where this caller cannot move it -- an unwritable parent, or a sticky
# parent such as /tmp holding another user's leftover -- is reported for a
# person to remove instead.

_lock_dir=
_lock_held=

# Whether PID names a process that can still release the lock. `kill -0` fails
# for a process that exists but belongs to another user, so a live holder in a
# shared TMPDIR would read as gone; ps answers for a process this user may not
# signal. A process that has exited but was not reaped by its parent -- a
# zombie -- answers both, yet it will never run again and can never release the
# lock, so ps is asked for its state too and Z is not a live holder. A state
# that cannot be read is left as alive: taking a live holder's lock is the
# failure this lock exists to prevent.
_lock_process_alive() {
  local state
  kill -0 "$1" 2>/dev/null || ps -p "$1" >/dev/null 2>&1 || return 1
  state=$(ps -p "$1" -o stat= 2>/dev/null) || return 0
  case $state in
    *Z*) return 1 ;;
  esac
  return 0
}

# The seconds a process has been running, from ps's POSIX etime field
# ([[dd-]hh:]mm:ss). ps cannot report a process that is gone, and prints
# nothing here either, so a caller never mistakes a missing process for a young
# one.
_lock_process_age() {
  local e days hms h= m= s= age
  e=$(ps -p "$1" -o etime= 2>/dev/null) || return 0
  e=${e#"${e%%[![:space:]]*}"}
  e=${e%"${e##*[![:space:]]}"}
  [ -n "$e" ] || return 0
  case $e in
    *-*) days=${e%%-*}; hms=${e#*-} ;;
    *) days=0; hms=$e ;;
  esac
  case $hms in
    *:*:*) h=${hms%%:*}; hms=${hms#*:}; m=${hms%%:*}; s=${hms#*:} ;;
    *:*) h=0; m=${hms%%:*}; s=${hms#*:} ;;
    *) return 0 ;;
  esac
  case $days$h$m$s in
    '' | *[!0-9]*) return 0 ;;
  esac
  # ps zero-pads each field, and bash reads 08 and 09 as bad octal.
  age=$((10#$days * 86400 + 10#$h * 3600 + 10#$m * 60 + 10#$s))
  printf '%s\n' "$age"
}

# The epoch second a lock was taken. ln -s stamps the link with the time it was
# made, so the link's modification time is when its holder took the lock. stat
# is asked for the link and not for what it points at (neither GNU's nor BSD's
# spelling follows a symlink unless told to), which matters here because a
# lock names a PID, so its target is not a file at all.
_lock_mtime() {
  local taken
  taken=$(stat -c %Y "$1" 2>/dev/null) || taken=$(stat -f %m "$1" 2>/dev/null) || return 1
  case $taken in
    '' | *[!0-9]*) return 1 ;;
  esac
  printf '%s\n' "$taken"
}

# Whether the PID a lock names cannot be the process that took it. A PID is
# unique only while its process lives: a holder killed while holding the lock
# leaves the number to be handed out again, and the process that gets it is
# alive but has never seen this lock, so `kill -0` alone would keep the lock
# from every later caller forever. The holder takes the lock no earlier than it
# started, so a recorded PID whose process has been running for less time than
# the lock has existed is not the holder. The comparison allows two seconds,
# because ps reports whole seconds.
#
# A lock whose time cannot be read is left alone: nobody can tell it from a live
# holder's, and taking a live holder's lock is the failure this lock exists to
# prevent.
_lock_pid_reused() {
  local pid=$1 since=$2 age
  case ${since:-} in
    '' | *[!0-9]*) return 1 ;;
  esac
  age=$(_lock_process_age "$pid")
  [ -n "$age" ] || return 1
  [ "$((age + 2))" -lt "$(( $(date +%s) - since ))" ]
}

# Whether this caller owns the lock symlink, which is what a sticky parent such
# as /tmp asks before it lets an entry be renamed. test -O cannot answer: it
# follows the link, and a lock whose holder is gone names a PID that is not a
# file, so -O is false even for the caller's own lock. ls -l describes the link
# itself, and -n gives the owner as a UID.
_lock_owned_by_me() {
  local listing
  listing=$(ls -ldn "$1" 2>/dev/null) || return 1
  # Word splitting is the parse: the third field is the owner's UID.
  # shellcheck disable=SC2086
  set -- $listing
  [ -n "${3:-}" ] && [ "$3" = "$(id -u)" ]
}

# Take a stale lock off the name. Renaming is one step, so the name is free even
# if what moved cannot be deleted, and of several callers that found the same
# stale lock only one moves it: the rest see the name free and retry.
#
# _lock_takeover DIR PID returns 0 when DIR was still the lock this caller
# judged stale and is now gone, 2 when the link that moved names another PID or
# DIR has gone, and 1 when the link cannot be moved aside at all. A link that
# names another PID was created by a holder between this caller's read and its
# rename, so it is put back while the name is free: it is a live lock, not this
# caller's to delete.
_lock_takeover() {
  local dir=$1 pid=$2 parent=${1%/*} stale="$1.stale.$$" moved
  # Look at the name once more, as late as possible: the caller decided from a
  # read of it, and a holder can have recorded itself since. A different PID
  # here is that holder, and its lock is not this caller's to move.
  if [ "$(readlink "$dir" 2>/dev/null || true)" != "$pid" ]; then
    return 2
  fi
  if ! mv "$dir" "$stale" 2>/dev/null; then
    # A move that failed with the link still at the name cannot succeed on a
    # later attempt unless the name changed under it, which is a retry: report
    # only a parent this caller cannot write, or a sticky parent keeping an
    # entry this caller does not own. Those are the leftovers a person removes.
    [ -L "$dir" ] || return 2
    if [ ! -w "$parent" ] || [ ! -x "$parent" ]; then
      return 1
    fi
    if [ -k "$parent" ] && ! _lock_owned_by_me "$dir"; then
      return 1
    fi
    return 2
  fi
  moved=$(readlink "$stale" 2>/dev/null || true)
  if [ "$moved" != "$pid" ]; then
    # The link that moved names another PID, so it was created after this
    # caller read the stale one. It is a live lock and not this caller's to
    # delete, so it goes back to the name even when another caller has taken
    # the name in the meantime: replacing that link is what keeps the moved
    # holder's lock, and a caller that took the name in the window reads it
    # back and sees it is not its own.
    mv "$stale" "$dir" 2>/dev/null || true
    return 2
  fi
  rm -f "$stale" 2>/dev/null || true
  return 0
}

lock_acquire() {
  local dir=${TMPDIR:-/tmp}/$1.lock
  local parent=${dir%/*} pid stale reason missing=0
  while :; do
    # ln writes *inside* an operand that is a directory instead of failing, so
    # a directory at the name -- a lock left by an older protocol, or anything
    # else -- is reported before the attempt rather than mistaken for a lock
    # this caller took. -L is tested first so the check never follows a lock's
    # target, which is a PID and not a path this caller means to inspect.
    if [ ! -L "$dir" ] && [ -d "$dir" ]; then
      echo "lock $dir: a directory is at the lock's name (likely left by an older version of this script); remove it by hand" >&2
      return 1
    fi
    if ln -s "$$" "$dir" 2>/dev/null; then
      # The name was free when ln created it, so this caller holds the lock.
      # A takeover that read a stale PID before this link existed can rename it
      # away a moment later; that caller puts a live link back, and this one
      # must not enter until it has read its own PID at the name.
      if [ "$(readlink "$dir" 2>/dev/null || true)" = "$$" ]; then
        break
      fi
      if [ ! -L "$dir" ] && [ -d "$dir" ]; then
        # ln wrote inside a directory the name resolved to, so there is nowhere
        # here to hold the lock; it is a leftover from the mkdir-based protocol
        # this file used to have, and only a person can clear it.
        echo "lock $dir: a directory is at the lock's name (likely left by an older version of this script); remove it by hand" >&2
        return 1
      fi
      # Otherwise this caller's link was moved aside (or its name taken) by a
      # takeover that is still finishing: go round and read what is there now.
      continue
    fi
    if [ ! -L "$dir" ]; then
      if [ -e "$dir" ]; then
        # A regular file at the name is not a lock this protocol can read, and
        # ln cannot replace it: report it rather than wait.
        echo "lock $dir: cannot create the lock directory" >&2
        return 1
      fi
      # Nothing at the name, so another caller released the lock between the
      # ln and here. Under contention a run of those is ordinary -- every one of
      # them means a caller held or was taking the lock -- so the bound is the
      # same minute an unusable parent is given, not a handful of turns.
      if [ ! -d "$parent" ] || [ ! -w "$parent" ] || [ ! -x "$parent" ]; then
        echo "lock $dir: cannot create the lock directory" >&2
        return 1
      fi
      missing=$((missing + 1))
      if [ "$missing" -gt 600 ]; then
        echo "lock $dir: cannot create the lock directory" >&2
        return 1
      fi
      sleep 0.1
      continue
    fi
    missing=0
    pid=$(readlink "$dir" 2>/dev/null) || pid=
    if [ -z "$pid" ]; then
      # A link that cannot be read is a name that changed between the test above
      # and this read, not a lock that names no holder: taking it over would
      # move the link that replaced it. Go round and read what is there now.
      missing=$((missing + 1))
      if [ "$missing" -gt 600 ]; then
        echo "lock $dir: cannot create the lock directory" >&2
        return 1
      fi
      sleep 0.1
      continue
    fi
    if [ "$pid" = "$$" ]; then
      # This caller's own link, put back by a takeover that renamed it away
      # while this caller was checking: it holds the lock after all.
      break
    fi
    stale=
    reason=
    case $pid in
      *[!0-9]*)
        # A link that does not name a PID names nobody: something other than a
        # lock this caller's protocol wrote was left at the name.
        stale=1
        reason="no holder recorded"
        ;;
      *)
        # A live holder keeps the lock however long it takes. Taking it would
        # let a second caller into the check-then-act and reintroduce the
        # name-conflict race this lock exists to prevent.
        if ! _lock_process_alive "$pid"; then
          stale=1
          reason="holder $pid is gone"
        elif _lock_pid_reused "$pid" "$(_lock_mtime "$dir")"; then
          # The number is alive but belongs to a process that started after the
          # lock was taken, so the holder is gone and its PID was handed on.
          stale=1
          reason="holder $pid is gone; its PID now names another process"
        fi
        ;;
    esac
    if [ -n "$stale" ]; then
      if _lock_takeover "$dir" "$pid"; then
        echo "lock $dir: $reason, taking it" >&2
        continue
      else
        case $? in
          2)
            # Either the link moved names a holder that recorded itself in
            # between, or the lock went away: there is nothing to remove by
            # hand, and the next ln settles which.
            ;;
          *)
            echo "lock $dir: cannot remove the stale lock directory; remove it by hand" >&2
            return 1
            ;;
        esac
      fi
    fi
    sleep 0.1
  done
  _lock_dir=$dir
  _lock_held=1
  trap lock_release EXIT
}

lock_release() {
  local parked
  if [ -n "${_lock_held:-}" ]; then
    # A takeover that is taking this lock over has moved this caller's link
    # aside to $dir.stale.<taker>, where the name no longer points at it. It is
    # still this caller's lock, so it is removed there too, rather than left
    # for the takeover to put back as a lock nobody holds.
    for parked in "$_lock_dir".stale.*; do
      [ -L "$parked" ] || continue
      [ "$(readlink "$parked" 2>/dev/null || true)" = "$$" ] || continue
      rm -f "$parked" 2>/dev/null || true
    done
    # Remove the lock this caller took, not whatever the name holds now: a lock
    # taken over while this caller worked belongs to its new holder.
    if [ "$(readlink "$_lock_dir" 2>/dev/null || true)" = "$$" ]; then
      rm -f "$_lock_dir" 2>/dev/null || true
    fi
    _lock_held=
    _lock_dir=
  fi
}
