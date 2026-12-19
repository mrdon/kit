#!/bin/sh
# Starts a local sandbox runner next to a dev Kit (`make dev` runs this in
# the background; `make dev-runner` runs it on its own).
#
# DEVELOPMENT ONLY. The runner is started with --host-root: sandboxes see
# this machine's own /usr read-only instead of the versioned sandbox image,
# so no image has to be built. Everything else is the real thing: real
# bubblewrap, no network in the sandbox, /home hidden, the real protocol.
# Production runners are installed with `kit-runner install` and never use
# --host-root.
#
# It waits for Kit, asks it for a registration token (POST /runner/dev-token,
# which exists only when KIT_ENV=dev and answers only to this machine),
# registers once into .dev-runner/ and then runs until stopped.
set -eu

cd "$(dirname "$0")/.."
port=${PORT:-8488}
url=${KIT_DEV_URL:-http://localhost:$port}
state=${KIT_DEV_RUNNER_DIR:-$PWD/.dev-runner}
bin=dist/kit-runner-dev

say() { echo "dev-runner: $*"; }

if ! command -v bwrap >/dev/null 2>&1; then
	say "bubblewrap is not installed, so no local sandbox runner (apt install bubblewrap)."
	exit 0
fi

go build -o "$bin" ./cmd/kit-runner
if ! "$bin" check >/dev/null 2>&1; then
	say "this machine cannot start a sandbox, so no local runner. Details:"
	"$bin" check || true
	exit 0
fi

register() {
	say "waiting for Kit at $url..."
	i=0
	until curl -fsS -o /dev/null "$url/health" 2>/dev/null; do
		i=$((i + 1))
		if [ "$i" -gt 120 ]; then
			say "Kit did not come up; giving up."
			exit 0
		fi
		sleep 1
	done
	reply=$(curl -sS -X POST "$url/runner/dev-token?slug=${KIT_DEV_SLUG:-}") || reply=""
	token=$(printf '%s' "$reply" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
	if [ -z "$token" ]; then
		say "Kit gave no registration token (${reply:-no answer}). Is KIT_ENV=dev set, and has make dev-setup run?"
		exit 0
	fi
	KIT_RUNNER_TOKEN=$token "$bin" register --state-dir "$state" --url "$url"
}

[ -f "$state/identity.json" ] || register

# Stopping this script stops the runner it started.
child=""
trap '[ -n "$child" ] && kill "$child" 2>/dev/null; exit 0' INT TERM

while :; do
	status=0
	"$bin" run --state-dir "$state" --host-root &
	child=$!
	wait "$child" || status=$?
	child=""
	case "$status" in
	77) # revoked (or the dev database was reset): register afresh
		say "this runner is no longer registered; registering again."
		rm -f "$state/identity.json"
		register
		;;
	0) ;; # asked to restart
	*) exit "$status" ;;
	esac
done
