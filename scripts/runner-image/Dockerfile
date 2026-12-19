# The sandbox root image: what agent code sees as / inside a kit-runner
# sandbox. It is never run as a container; scripts/build-runner-image.sh
# exports its filesystem as a tarball that runners fetch from Kit, verify
# by sha256, unpack once and mount read-only.
#
# Sandboxes have no network, so everything an agent may need is baked in
# here. Adding a package means a new image version.
FROM debian:12-slim

RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      python3 python3-pandas python3-numpy python3-openpyxl python3-xlrd \
      python3-pypdf python3-dateutil python3-yaml python3-lxml python3-bs4 \
      jq file less unzip zip bzip2 xz-utils gawk sed grep diffutils patch \
      sqlite3 poppler-utils ca-certificates tzdata \
 && apt-get clean \
 && rm -rf /var/lib/apt/lists/* /var/cache/apt/* /var/log/* /usr/share/doc/* /usr/share/man/* \
 && ln -sf python3 /usr/bin/python
