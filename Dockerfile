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
RUN apk add --no-cache exiftool libwebp-tools tini

COPY --from=build /out/photo-gallery /app/photo-gallery

EXPOSE 8080

ENV ADDR=:8080
ENV PHOTO_ROOT=/photos
# Persist the index cache and generated thumbnails here. Mount a writable volume
# at /cache to make them survive container recreation; otherwise they live in the
# container's ephemeral layer and are regenerated for each fresh container.
ENV GALLERY_CACHE=/cache/index.gob
ENV THUMB_CACHE=/cache/thumbs

ENTRYPOINT ["/sbin/tini", "--"]
CMD ["/app/photo-gallery"]
