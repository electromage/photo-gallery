package gallery

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
	"io"

	_ "golang.org/x/image/webp" // register the WebP decoder with package image
)

// maxWebPMetadataChunk bounds how much of an EXIF or XMP chunk is read. Real
// metadata is a few KiB; a larger chunk is either unusual or hostile.
const maxWebPMetadataChunk = 1 << 20 // 1 MiB

// isWebP reports whether b starts with a WebP RIFF header.
func isWebP(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WEBP"
}

// webpMetadata returns the raw EXIF (a TIFF block) and XMP chunks of a WebP file.
// In a WebP these come after the image data, usually at the end of the file, so
// they are found by walking the RIFF chunk headers and seeking past the payloads
// rather than by scanning a prefix of the file as for JPEG.
func webpMetadata(r io.ReadSeeker) (exifData, xmp []byte) {
	var hdr [12]byte
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, nil
	}
	if _, err := io.ReadFull(r, hdr[:]); err != nil || !isWebP(hdr[:]) {
		return nil, nil
	}
	riffEnd := int64(binary.LittleEndian.Uint32(hdr[4:8])) + 8

	pos := int64(12)
	for pos+8 <= riffEnd {
		var ch [8]byte
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			break
		}
		if _, err := io.ReadFull(r, ch[:]); err != nil {
			break
		}
		id := string(ch[0:4])
		size := int64(binary.LittleEndian.Uint32(ch[4:8]))

		if (id == "EXIF" && exifData == nil) || (id == "XMP " && xmp == nil) {
			if size > 0 && size <= maxWebPMetadataChunk {
				buf := make([]byte, size)
				if _, err := io.ReadFull(r, buf); err == nil {
					if id == "EXIF" {
						// Some writers keep the JPEG APP1 "Exif\0\0" prefix.
						exifData = bytes.TrimPrefix(buf, []byte("Exif\x00\x00"))
					} else {
						xmp = buf
					}
				}
			}
			if exifData != nil && xmp != nil {
				break
			}
		}
		pos += 8 + size + size&1 // payloads are padded to an even length
	}
	return exifData, xmp
}

// flattenAlpha draws an image with transparency onto white. Renditions and
// resized downloads are encoded without an alpha channel (JPEG, or WebP made
// from an opaque image), so transparent areas would otherwise turn black.
func flattenAlpha(img image.Image) image.Image {
	if o, ok := img.(interface{ Opaque() bool }); ok && o.Opaque() {
		return img
	}
	b := img.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Over)
	return dst
}
