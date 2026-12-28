FROM golang:1.27-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/photo-gallery .

FROM alpine:3.25
WORKDIR /app

# exiftool provides the richest metadata (incl. Nikon/Canon lens names); libwebp-tools
# provides cwebp for smaller WebP thumbnails/previews. Both are optional — without
# them the app falls back to a built-in EXIF reader and JPEG renditions. tini runs
# as PID 1 so `docker stop` signals reach the app (for a graceful shutdown) and the
# exiftool helper process is reaped instead of being left as a zombie.
#
# su-exec lets the entrypoint drop from root to the unprivileged runtime user
# (PUID/PGID, default 1000:1000) after fixing up cache ownership.
RUN apk add --no-cache exiftool libwebp-tools tini su-exec

COPY --from=build /out/photo-gallery /app/photo-gallery
COPY docker-entrypoint.sh /app/docker-entrypoint.sh

EXPOSE 8080

ENV ADDR=:8080
ENV PHOTO_ROOT=/photos
# Persist the index cache and generated thumbnails here. Mount a writable volume
# at /cache to make them survive container recreation; otherwise they live in the
# container's ephemeral layer and are regenerated for each fresh container.
ENV GALLERY_CACHE=/cache/index.gob
ENV THUMB_CACHE=/cache/thumbs

# The gallery runs as this user/group; set them to the owner of your photos if
# those aren't world-readable. The entrypoint fixes /cache ownership to match.
ENV PUID=1000 PGID=1000

ENTRYPOINT ["/sbin/tini", "--", "/app/docker-entrypoint.sh"]
CMD ["/app/photo-gallery"]
