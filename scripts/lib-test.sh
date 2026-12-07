#!/usr/bin/env bash
# Helpers shared by the shell tests in scripts/.

# require_docker WHAT succeeds when a Docker daemon is reachable, and otherwise
# prints why and exits 77. A shell test exits 77 (the automake skip code) when
# the host cannot run it at all; scripts/check.sh reports that as a skip rather
# than a failure, so the gate keeps working where it is documented to: with
# CAIRN_TEST_DATABASE_URL pointing at an external server and no Docker daemon.
# 2 would not do: bash returns it for a script's syntax error, so a broken test
# would read as a skip.
require_docker() {
	docker info >/dev/null 2>&1 && return 0
	echo "skip: no Docker daemon, so $* cannot run here" >&2
	exit 77
}

# tcp_connects HOST PORT [SECONDS] succeeds when something accepts a TCP
# connection, and fails when the connection is refused or does not complete
# within SECONDS (default 1).
#
# bash opens /dev/tcp as a builtin, but a connect that is not refused can block
# indefinitely, so the attempt runs in a background subshell and this waits for
# it only as long as it is allowed to take. `timeout` would bound it, but that
# is a GNU/coreutils command macOS does not ship; the same restriction that
# keeps flock out of lib-lock.sh applies here. Only bash, sleep and kill are
# used, which both platforms ship.
tcp_connects() {
	local host=$1 port=$2 seconds=${3:-1} pid ticks=0 limit
	limit=$((seconds * 10))
	(exec 3<>"/dev/tcp/${host}/${port}") 2>/dev/null &
	pid=$!
	while kill -0 "$pid" 2>/dev/null; do
		if [ "$ticks" -ge "$limit" ]; then
			kill "$pid" 2>/dev/null || true
			wait "$pid" 2>/dev/null || true
			return 1
		fi
		sleep 0.1
		ticks=$((ticks + 1))
	done
	wait "$pid"
}
