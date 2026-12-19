#!/bin/sh
# Builds the kit-runner release: static linux/amd64 and linux/arm64
# binaries, SHA256SUMS, VERSION and, when a key is available, a detached
# signature beside each binary. `make runner-dist`, the Docker image build
# and the GitHub release workflow all run this one script, so the three
# always produce the same files.
#
#   scripts/build-runner-dist.sh [out-dir]          (default: dist/runner)
#
# Environment:
#   RUNNER_VERSION            version to stamp; default: cmd/kit-runner/VERSION
#   KIT_RUNNER_UPDATE_PUBKEY  base64 ed25519 public key compiled into the
#                             runners for self-update; default: the contents
#                             of cmd/kit-runner/release.pub, if that exists
#   KIT_RUNNER_SIGNING_KEY    base64 ed25519 private key; if set, each binary
#                             is signed (kit-runner release-keygen makes a pair)
#   RUNNER_GOTOOLCHAIN        Go toolchain to build with; default go1.25.1, the
#                             Makefile's pin. Every build of a version must use
#                             the same one or the bytes (and so the signatures)
#                             differ.
#   KIT_RUNNER_RELEASE_URL    if set and no signing key is given, fetch the
#                             .sig files of this version from there (a GitHub
#                             release's download URL) and keep each one only
#                             if it verifies against the binary built here.
#                             The build is reproducible, so a deploy can carry
#                             signed runners without ever holding the key.
#
# The signature covers the version, the architecture and the binary's
# sha256, and is exactly what a runner's self-update verifies.
set -eu

cd "$(dirname "$0")/.."
out=${1:-dist/runner}
version=${RUNNER_VERSION:-$(tr -d '[:space:]' < cmd/kit-runner/VERSION)}
pubkey=${KIT_RUNNER_UPDATE_PUBKEY:-}
if [ -z "$pubkey" ] && [ -f cmd/kit-runner/release.pub ]; then
	pubkey=$(tr -d '[:space:]' < cmd/kit-runner/release.pub)
fi
arches="amd64 arm64"
GOTOOLCHAIN=${RUNNER_GOTOOLCHAIN:-go1.25.1}
export GOTOOLCHAIN

case "$version" in
v[0-9]*.[0-9]*.[0-9]*) ;;
*) echo "build-runner-dist: version '$version' is not vMAJOR.MINOR.PATCH" >&2; exit 1 ;;
esac

mkdir -p "$out"
rm -f "$out"/kit-runner-linux-* "$out/SHA256SUMS" "$out/VERSION"

# No commit or date is stamped in, and -trimpath/-buildvcs=false keep the
# checkout's location and state out: the same source and Go version give
# the same bytes anywhere.
ldflags="-s -w -X github.com/mrdon/kit/internal/buildinfo.Version=$version -X main.updatePublicKey=$pubkey"
for arch in $arches; do
	echo "Building kit-runner $version for linux/$arch..."
	CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
		-ldflags "$ldflags" -o "$out/kit-runner-linux-$arch" ./cmd/kit-runner
done

(cd "$out" && sha256sum kit-runner-linux-amd64 kit-runner-linux-arm64 > SHA256SUMS)
echo "$version" > "$out/VERSION"

# The release tooling lives in kit-runner itself; run it for this machine.
tool() { go run ./cmd/kit-runner "$@"; }

verify() { # arch -> 0 if the .sig verifies against $pubkey
	[ -n "$pubkey" ] && tool release-verify --version "$version" --arch "$1" --pubkey "$pubkey" "$out/kit-runner-linux-$1"
}

signed=""
if [ -n "${KIT_RUNNER_SIGNING_KEY:-}" ]; then
	for arch in $arches; do
		tool release-sign --version "$version" --arch "$arch" "$out/kit-runner-linux-$arch"
		if [ -n "$pubkey" ] && ! verify "$arch"; then
			echo "build-runner-dist: the signing key does not match the public key built into the runners" >&2
			exit 1
		fi
	done
	signed="signed with KIT_RUNNER_SIGNING_KEY"
elif [ -n "${KIT_RUNNER_RELEASE_URL:-}" ] && [ -n "$pubkey" ]; then
	got=0
	for arch in $arches; do
		sig="$out/kit-runner-linux-$arch.sig"
		url="${KIT_RUNNER_RELEASE_URL%/}/kit-runner-linux-$arch.sig"
		if { command -v curl >/dev/null && curl -fsSL -o "$sig" "$url"; } ||
			{ command -v wget >/dev/null && wget -q -O "$sig" "$url"; }; then
			if verify "$arch" 2>/dev/null; then
				got=$((got + 1))
				continue
			fi
			echo "build-runner-dist: the released signature for $arch does not match this build; dropping it" >&2
		fi
		rm -f "$sig"
	done
	[ "$got" -gt 0 ] && signed="$got signature(s) taken from $KIT_RUNNER_RELEASE_URL"
fi

echo
echo "Runner release $version in $out:"
ls -l "$out"
if [ -z "$pubkey" ]; then
	cat >&2 <<'WARN'

  ********************************************************************
  *  NO RELEASE PUBLIC KEY: these runners will NEVER self-update.    *
  *  Set KIT_RUNNER_UPDATE_PUBKEY or add cmd/kit-runner/release.pub. *
  ********************************************************************
WARN
fi
if [ -z "$signed" ]; then
	cat >&2 <<'WARN'

  ********************************************************************
  *  UNSIGNED BUILD: no .sig files were written. Runners will refuse *
  *  to self-update to these binaries. Set KIT_RUNNER_SIGNING_KEY to *
  *  sign them.                                                      *
  ********************************************************************
WARN
else
	echo "Signatures: $signed"
fi
