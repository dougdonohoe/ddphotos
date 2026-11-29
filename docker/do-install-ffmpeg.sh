#!/bin/bash
#
# Installs ffmpeg and ffprobe into DDPHOTOS_FFMPEG_DIR, which the ddphotos wrapper mounts
# as the named Docker volume 'ddphotos-ffmpeg' so the download survives --rm containers.
#
# Why on demand rather than baked into the image:
#
#   * Size. `apt-get install ffmpeg` on bookworm-slim pulls 200 packages and 448MB, almost
#     all of it SDL2/X11/Wayland dragged in by ffplay via libavdevice. There is no way to
#     opt out, it is a hard dependency of the Debian package. Every photo-only user would
#     pay that cost for a feature they never use.
#   * Licensing. H.264 encoding needs libx264, which is GPL. Shipping it inside the
#     published image would make us a redistributor of a GPL binary; downloading it on the
#     user's own machine at first use sidesteps that entirely.
#
# This mirrors how wrangler and surge already work here: `npx --yes` downloading into the
# ddphotos-npm-cache volume on first run. Unlike npx, the download is checksum-verified.
#
set -euo pipefail

# The rolling "latest" release rather than a dated autobuild tag. BtbN prunes autobuilds to
# the last 14 dailies plus one snapshot per month for two years, so a dated tag 404s about two
# weeks after it is set, which is exactly how this broke once already. "latest" is the only
# URL BtbN guarantees stays live.
#
# BtbN over the smaller johnvansickle builds because its assets are GitHub-hosted and it
# publishes a SHA-256 sidecar; johnvansickle publishes MD5 only.
FFMPEG_TAG="latest"
FFMPEG_BASE="https://github.com/BtbN/FFmpeg-Builds/releases/download/${FFMPEG_TAG}"

# The major version we track. The minor is not named here: BtbN publishes only the newest
# two release branches under "latest" and drops the older one's assets when a new minor
# ships, so a hardcoded n9.0 404'd the day 9.1 came out, in every image already published.
# Instead we pick the newest 9.x listed in checksums.sha256 (below), which picks up minor
# releases and bugfixes without jumping a major version. A new major is a deliberate edit.
FFMPEG_MAJOR=9

# GPL builds: the LGPL variants omit libx264, which is exactly what we need to encode H.264.
case "$(uname -m)" in
    x86_64|amd64)   FFMPEG_ARCH="linux64" ;;
    aarch64|arm64)  FFMPEG_ARCH="linuxarm64" ;;
    *)
        echo "Error: no ffmpeg build published for architecture $(uname -m)." >&2
        echo "       Install ffmpeg yourself and set DDPHOTOS_FFMPEG_DIR to its directory." >&2
        exit 1
        ;;
esac

DEST="${DDPHOTOS_FFMPEG_DIR:-/opt/ddphotos/ffmpeg}"
FORCE=false
[ "${1:-}" = "--force" ] && FORCE=true

if [ "$FORCE" = false ] && [ -x "$DEST/ffmpeg" ] && [ -x "$DEST/ffprobe" ]; then
    echo "ffmpeg is already installed in $DEST"
    "$DEST/ffmpeg" -version | head -1
    echo
    echo "Use 'ddphotos install-ffmpeg --force' to reinstall."
    exit 0
fi

mkdir -p "$DEST"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# The assets under "latest" are rebuilt in place, so a hardcoded checksum would go stale the
# same way a dated tag does. Verify against the sidecar BtbN publishes next to them instead:
# that catches a truncated or corrupted download, though it no longer pins one exact build.
# Fetched first because it is also the list we choose the asset from.
curl -fsSL --retry 3 --retry-all-errors -o "$TMP/checksums.sha256" "$FFMPEG_BASE/checksums.sha256"

# Asset names look like ffmpeg-n9.1-latest-linux64-gpl-9.1.tar.xz. The anchored pattern skips
# the -shared variants and master; sort -V orders 9.10 above 9.9.
FFMPEG_FILE=$(awk '{ print $2 }' "$TMP/checksums.sha256" \
    | grep -E "^ffmpeg-n${FFMPEG_MAJOR}\.[0-9]+-latest-${FFMPEG_ARCH}-gpl-${FFMPEG_MAJOR}\.[0-9]+\.tar\.xz$" \
    | sort -V | tail -1 || true)
if [ -z "$FFMPEG_FILE" ]; then
    echo "Error: no ffmpeg ${FFMPEG_MAJOR}.x ${FFMPEG_ARCH} GPL build is listed in" >&2
    echo "       $FFMPEG_BASE/checksums.sha256" >&2
    echo "       Install ffmpeg yourself and set DDPHOTOS_FFMPEG_DIR to its directory." >&2
    exit 1
fi
FFMPEG_SHA256=$(awk -v f="$FFMPEG_FILE" '$2 == f { print $1 }' "$TMP/checksums.sha256")

echo "Installing ffmpeg for video support (one time, cached in the ddphotos-ffmpeg volume)."
echo "  source: $FFMPEG_BASE/$FFMPEG_FILE"
echo "  target: $DEST"
echo

curl -fSL --retry 3 --retry-all-errors --progress-bar -o "$TMP/ffmpeg.tar.xz" "$FFMPEG_BASE/$FFMPEG_FILE"

echo "Verifying checksum ..."
echo "$FFMPEG_SHA256  $TMP/ffmpeg.tar.xz" | sha256sum -c - || {
    echo "Error: checksum mismatch. Refusing to install." >&2
    exit 1
}

echo "Extracting ..."
# Only the two executables; the archive also carries ffplay, docs and headers we never use.
tar -xJf "$TMP/ffmpeg.tar.xz" -C "$TMP" --strip-components=2 --wildcards \
    '*/bin/ffmpeg' '*/bin/ffprobe'
install -m 0755 "$TMP/ffmpeg" "$TMP/ffprobe" "$DEST/"

echo
echo "Installed:"
"$DEST/ffmpeg" -version | head -1
"$DEST/ffprobe" -version | head -1
