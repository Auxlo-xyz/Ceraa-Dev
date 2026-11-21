#!/usr/bin/env bash
# Reference launcher for the Ceraa supervisor.
#
# The supervisor invokes this with no arguments, no stdin and the log on
# stdout, so a bare call must start the daemon: a bare `ceraa` prints its
# help and exits zero, which the supervisor would read as a crash loop.
# Copy this beside the binary as RUNTIME_DIR/run_ceraa.sh and keep
# RUNTIME_DIR/env.sh (mode 600, never committed) next to it.
#
# RUNTIME_DIR and TELEGRAM_BOT_TOKEN may also come from the environment, in
# which case the file is skipped and the variables are used as-is.
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
# env.sh wins: an inherited TELEGRAM_BOT_TOKEN (e.g. from a shared shell that
# also set up another bot) must not silently override the owner-managed file.
if [ -r "$HERE/env.sh" ]; then
	# set -a, or sourcing only sets shell variables and none of them reach the
	# child: every key in env.sh except the one exported below would be dropped
	# silently, which is the whole reason the file exists.
	set -a
	# shellcheck disable=SC1091
	. "$HERE/env.sh"
	set +a
fi
export TELEGRAM_BOT_TOKEN="${TELEGRAM_BOT_TOKEN:-}"

# GC guardrails: the box culls the fattest background process over its ~3 GiB
# budget, so cap the Go heap well under that and hand freed pages straight
# back to the OS (MADV_FREE keeps them counted in RSS). gctrace logs each GC
# so the real live heap stays visible.
export GOMEMLIMIT="${GOMEMLIMIT:-800MiB}"
# Keep the heap near its live size instead of letting it drift to twice
# the peak; the binary lowers its own GOGC only when the environment sets none.
export GOGC="${GOGC:-40}"
export GODEBUG="${GODEBUG:-madvdontneed=1,gctrace=1}"
# glibc spawns a malloc arena per thread; the CGO/faze engine's threads were
# holding ~15 MB of touched arena pages at idle. Two arenas bound that.
export MALLOC_ARENA_MAX="${MALLOC_ARENA_MAX:-2}"

if [ $# -eq 0 ]; then
	set -- start
fi
exec "$HERE/bin/ceraa" "$@"
