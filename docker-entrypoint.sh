#!/bin/sh
# Container entrypoint: runs briefly as root to make the cache writable by the
# unprivileged runtime user, then drops privileges and execs the gallery. Nothing
# that handles requests or parses photos (the app, exiftool, cwebp) runs as root.
#
#   PUID / PGID  numeric user/group the gallery runs as (default 1000:1000). Set
#                them to the owner of your photo files if those aren't readable
#                by others (e.g. mode 600 or 700).
set -eu

if [ "$(id -u)" != 0 ]; then
	# Started with `docker run --user …`: already unprivileged, nothing to fix up.
	exec "$@"
fi

PUID="${PUID:-1000}"
PGID="${PGID:-1000}"
case "$PUID:$PGID" in
	*[!0-9:]* | :* | *:)
		echo "PUID and PGID must be numeric (got PUID=$PUID PGID=$PGID)" >&2
		exit 1
		;;
esac
if [ "$PUID" = 0 ] || [ "$PGID" = 0 ]; then
	echo "refusing to run as root: PUID and PGID must be non-zero" >&2
	exit 1
fi

# Hand the cache locations to the runtime user. Volumes created by older,
# root-run versions of this image are root-owned; only entries with the wrong
# owner are changed, so this is quick on every start after the first.
photos="$(realpath "${PHOTO_ROOT:-/photos}" 2>/dev/null || echo "${PHOTO_ROOT:-/photos}")"
own() {
	[ -n "$1" ] || return 0
	mkdir -p "$1" 2>/dev/null || true
	dir="$(realpath "$1" 2>/dev/null || echo "$1")"
	# Never chown the filesystem root, or anything overlapping the photo library.
	case "$dir" in /) echo "warning: not changing ownership of /" >&2; return 0 ;; esac
	case "$photos/" in "$dir"/*) echo "warning: $dir contains the photo root; not changing its ownership" >&2; return 0 ;; esac
	case "$dir/" in "$photos"/*) echo "warning: $dir is inside the photo root; not changing its ownership" >&2; return 0 ;; esac
	find "$dir" \( ! -user "$PUID" -o ! -group "$PGID" \) -exec chown "$PUID:$PGID" {} + 2>/dev/null ||
		echo "warning: could not change ownership of $dir to $PUID:$PGID; caching may fail" >&2
}
own "${THUMB_CACHE:-}"
if [ -n "${GALLERY_CACHE:-}" ]; then
	own "$(dirname "$GALLERY_CACHE")"
fi

if ! su-exec "$PUID:$PGID" test -r "${PHOTO_ROOT:-/photos}" -a -x "${PHOTO_ROOT:-/photos}"; then
	echo "warning: ${PHOTO_ROOT:-/photos} is not readable by $PUID:$PGID; set PUID/PGID to the owner of your photos" >&2
fi

# exiftool (Perl) loads ~/.ExifTool_config if present; point HOME at a directory
# the runtime user can't write to, so nothing can plant one.
export HOME=/app
exec su-exec "$PUID:$PGID" "$@"
