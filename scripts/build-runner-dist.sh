#!/bin/sh
# Builds the kit-runner binaries Kit serves: static linux/amd64 and
# linux/arm64, SHA256SUMS, VERSION and, for a release, a detached signature
# beside each binary. `make runner-dist`, the Docker image build and the
# GitHub release workflow all run this one script.
#
#   scripts/build-runner-dist.sh [out-dir]          (default: dist/runner)
#
# WHAT VERSION A BUILD CLAIMS
#
# A build is a RELEASE, stamped plain vMAJOR.MINOR.PATCH, only when
#   - RUNNER_VERSION names it (the release workflow does, from the tag), or
#   - the signatures published for cmd/kit-runner/VERSION verify against
#     the binaries built here: the build is reproducible, so that proves
#     this source IS that release.
# Every other build is stamped <VERSION>-dev.<id>, where <id> is the git
# commit (plus ".dirty"), or a hash of the runner's sources when there is
# no git (the Docker build). Two different builds therefore never claim
# the same version, and a dev build is never signed, never offered as an
# update and never updates itself: only a plain vX.Y.Z takes part in
# self-update.
#
# THE GO TOOLCHAIN
#
# go.mod's `go` line is the one place the Go version is written. This
# script builds with whatever `go` is on the PATH and never downloads
# another (GOTOOLCHAIN=local): a build must not depend on a network fetch.
# If that Go is not go.mod's version the build still works, but its bytes
# differ from the release's, so it cannot be a release and says so.
#
# Environment:
#   RUNNER_VERSION            build this release, e.g. v0.2.0
#   KIT_RUNNER_UPDATE_PUBKEY  base64 ed25519 public key compiled into the
#                             runners for self-update; default: the contents
#                             of cmd/kit-runner/release.pub, if that exists
#   KIT_RUNNER_SIGNING_KEY    base64 ed25519 private key; signs a release
#                             (needs RUNNER_VERSION)
#   KIT_RUNNER_RELEASE_URL    where the release's .sig files are published;
#                             default, when there is a public key:
#                             https://github.com/mrdon/kit/releases/download/runner-<VERSION>
#                             Set to "none" to fetch nothing.
#
# The signature covers the version, the architecture and the binary's
# sha256, and is exactly what a runner's self-update verifies.
set -eu

cd "$(dirname "$0")/.."
out=${1:-dist/runner}
arches="amd64 arm64"
base=$(tr -d '[:space:]' < cmd/kit-runner/VERSION)
pubkey=${KIT_RUNNER_UPDATE_PUBKEY:-}
if [ -z "$pubkey" ] && [ -f cmd/kit-runner/release.pub ]; then
	pubkey=$(tr -d '[:space:]' < cmd/kit-runner/release.pub)
fi
release_url=${KIT_RUNNER_RELEASE_URL:-}
if [ -z "$release_url" ] && [ -n "$pubkey" ]; then
	release_url="https://github.com/mrdon/kit/releases/download/runner-$base"
fi
[ "$release_url" = "none" ] && release_url=""

is_release() { echo "$1" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; }
if ! is_release "$base"; then
	echo "build-runner-dist: cmd/kit-runner/VERSION ('$base') is not vMAJOR.MINOR.PATCH" >&2
	exit 1
fi
if [ -n "${RUNNER_VERSION:-}" ] && ! is_release "$RUNNER_VERSION"; then
	echo "build-runner-dist: RUNNER_VERSION '$RUNNER_VERSION' is not vMAJOR.MINOR.PATCH" >&2
	exit 1
fi
if [ -n "${KIT_RUNNER_SIGNING_KEY:-}" ] && [ -z "${RUNNER_VERSION:-}" ]; then
	echo "build-runner-dist: KIT_RUNNER_SIGNING_KEY is set but RUNNER_VERSION is not." >&2
	echo "  Only a release is signed. Say which: RUNNER_VERSION=$base make runner-dist" >&2
	exit 1
fi

# One toolchain, the local one, never a download.
GOTOOLCHAIN=local
export GOTOOLCHAIN
want_go="go$(awk '$1 == "go" { print $2; exit }' go.mod)"
have_go=$(go env GOVERSION)
go_matches=1
if [ "$have_go" != "$want_go" ]; then
	go_matches=0
	cat >&2 <<WARN

  build-runner-dist: building with $have_go, but go.mod says $want_go.
  The binaries will work, but will not be byte-identical to a release's,
  so they cannot carry its signatures.

WARN
fi

# dev_id names this exact source when it is not a release.
dev_id() {
	if id=$(git rev-parse --short=12 HEAD 2>/dev/null); then
		[ -n "$(git status --porcelain 2>/dev/null)" ] && id="$id.dirty"
		echo "$id"
		return
	fi
	# No git (the Docker build context): hash what the runner is built from.
	find cmd/kit-runner internal/sandbox/runner internal/sandbox/proto internal/buildinfo go.mod go.sum \
		-type f ! -name '*_test.go' | LC_ALL=C sort | xargs sha256sum | sha256sum | cut -c1-12 | sed 's/^/src./'
}

# build <version>: compile both architectures into $out. No commit or
# date is stamped in, and -trimpath/-buildvcs=false keep the checkout's
# location and state out: the same source and Go give the same bytes.
build() {
	rm -f "$out"/kit-runner-linux-* "$out/SHA256SUMS" "$out/VERSION"
	ldflags="-s -w -X github.com/mrdon/kit/internal/buildinfo.Version=$1 -X main.updatePublicKey=$pubkey"
	for arch in $arches; do
		echo "Building kit-runner $1 for linux/$arch..."
		CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
			-ldflags "$ldflags" -o "$out/kit-runner-linux-$arch" ./cmd/kit-runner
	done
	version=$1
}

# The release tooling lives in kit-runner itself; run it for this machine.
tool() { go run ./cmd/kit-runner "$@"; }

verify() { # arch -> 0 if the .sig verifies against $pubkey
	[ -n "$pubkey" ] && tool release-verify --version "$version" --arch "$1" --pubkey "$pubkey" "$out/kit-runner-linux-$1"
}

fetch() { # url file
	{ command -v curl >/dev/null && curl -fsSL --max-time 30 -o "$2" "$1"; } ||
		{ command -v wget >/dev/null && wget -q -T 30 -O "$2" "$1"; }
}

# fetch_signatures: 0 if every architecture got a published signature
# that verifies against the binary just built.
fetch_signatures() {
	for arch in $arches; do
		sig="$out/kit-runner-linux-$arch.sig"
		if ! fetch "${release_url%/}/kit-runner-linux-$arch.sig" "$sig" 2>/dev/null; then
			echo "build-runner-dist: no published signature for $version/$arch at $release_url" >&2
			rm -f "$out"/*.sig
			return 1
		fi
		if ! verify "$arch" 2>/dev/null; then
			echo "build-runner-dist: the published signature for $version/$arch does not match this build (this source is not that release)" >&2
			rm -f "$out"/*.sig
			return 1
		fi
	done
}

mkdir -p "$out"
signed=""
if [ -n "${RUNNER_VERSION:-}" ]; then
	build "$RUNNER_VERSION"
	if [ -n "${KIT_RUNNER_SIGNING_KEY:-}" ]; then
		for arch in $arches; do
			tool release-sign --version "$version" --arch "$arch" "$out/kit-runner-linux-$arch"
			if [ -n "$pubkey" ] && ! verify "$arch"; then
				echo "build-runner-dist: the signing key does not match the public key built into the runners" >&2
				exit 1
			fi
		done
		signed="signed with KIT_RUNNER_SIGNING_KEY"
	fi
elif [ -n "$release_url" ] && [ -n "$pubkey" ] && [ "$go_matches" = 1 ]; then
	# Is this source the published release? Build it as that and see.
	build "$base"
	if fetch_signatures; then
		signed="published signatures from $release_url, verified against this build"
	else
		build "$base-dev.$(dev_id)"
	fi
else
	build "$base-dev.$(dev_id)"
fi

(cd "$out" && sha256sum kit-runner-linux-amd64 kit-runner-linux-arm64 > SHA256SUMS)
echo "$version" > "$out/VERSION"

echo
echo "Runner build $version in $out:"
ls -l "$out"
if [ -z "$pubkey" ]; then
	cat >&2 <<'WARN'

  ********************************************************************
  *  NO RELEASE PUBLIC KEY: these runners will NEVER self-update.    *
  *  Create the key pair (kit-runner release-keygen), commit the     *
  *  public half as cmd/kit-runner/release.pub, and keep the private *
  *  half as the KIT_RUNNER_SIGNING_KEY secret of the release        *
  *  workflow.                                                       *
  ********************************************************************
WARN
fi
if [ -z "$signed" ]; then
	cat >&2 <<'WARN'

  ********************************************************************
  *  UNSIGNED BUILD: no .sig files were written, so no runner will   *
  *  self-update to these binaries. They install and run normally.   *
  ********************************************************************
WARN
else
	echo "Signatures: $signed"
fi
