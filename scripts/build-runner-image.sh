#!/bin/sh
# Builds the sandbox root image (scripts/runner-image/Dockerfile: Debian
# slim with python3, pandas, openpyxl, pypdf and common CLI tools) and
# exports it as the tarball kit-runner mounts read-only as / in a sandbox.
#
#   scripts/build-runner-image.sh [version] [out-dir]
#       version   default: today's date, e.g. 2026.12.19
#       out-dir   default: dist/runner-images
#
# Needs Docker, only to assemble the filesystem; nothing runs as a
# container afterwards. To use the result, point Kit at it:
#
#   KIT_RUNNER_IMAGE_DIR=<out-dir>   directory holding <version>.tar.gz
#   KIT_RUNNER_IMAGE=<version>       the version sessions use by default
#
# Runners fetch <version>.tar.gz from Kit on first use, check it against
# the sha256 Kit computes from this file, and cache it. An image is
# immutable: to change one, build a new version.
set -eu

cd "$(dirname "$0")/.."
version=${1:-$(date -u +%Y.%m.%d)}
out=${2:-dist/runner-images}
tag="kit-runner-image:$version"

case "$version" in
[A-Za-z0-9]*) ;;
*) echo "build-runner-image: version must start with a letter or digit" >&2; exit 1 ;;
esac
if [ -e "$out/$version.tar.gz" ]; then
	echo "build-runner-image: $out/$version.tar.gz already exists; images are immutable, pick a new version" >&2
	exit 1
fi

mkdir -p "$out"
docker build -t "$tag" scripts/runner-image
cid=$(docker create "$tag" /bin/true)
trap 'docker rm -f "$cid" >/dev/null 2>&1 || true' EXIT
docker export "$cid" | gzip -n > "$out/$version.tar.gz.tmp"
mv "$out/$version.tar.gz.tmp" "$out/$version.tar.gz"

echo
echo "Sandbox image $version: $out/$version.tar.gz"
(cd "$out" && sha256sum "$version.tar.gz" && ls -lh "$version.tar.gz" | awk '{print "size: " $5}')
echo "Use it with:  KIT_RUNNER_IMAGE_DIR=$out  KIT_RUNNER_IMAGE=$version"
