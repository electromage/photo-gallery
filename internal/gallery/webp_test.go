package gallery

import (
	"bytes"
	"encoding/binary"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// testdata/photo.webp is a 40x20 lossy WebP made with cwebp, then tagged with
// exiftool: Orientation 6 (rotate 90° CW), DateTimeOriginal 2024:05:06 07:08:09,
// Model TestCam, XMP title "Sunset" and subject "beach". Its EXIF and XMP chunks
// come after the image data, as in WebPs from real tools.
//
// testdata/alpha.webp is a 16x16 lossless WebP: transparent left half, opaque
// red right half.

func copyFixture(t *testing.T, name, dst string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadMetadataWebP(t *testing.T) {
	md, err := readMetadata(filepath.Join("testdata", "photo.webp"))
	if err != nil {
		t.Fatal(err)
	}
	if md.orient != 6 {
		t.Errorf("orient = %d, want 6", md.orient)
	}
	if md.width != 20 || md.height != 40 {
		t.Errorf("display size = %dx%d, want 20x40 (40x20 rotated)", md.width, md.height)
	}
	if want := time.Date(2024, 5, 6, 7, 8, 9, 0, md.takenAt.Location()); !md.takenAt.Equal(want) {
		t.Errorf("takenAt = %v, want %v", md.takenAt, want)
	}
	if md.title != "Sunset" {
		t.Errorf("title = %q, want Sunset", md.title)
	}
	if !slices.Contains(md.tags, "beach") {
		t.Errorf("tags = %v, want beach", md.tags)
	}
	found := false
	for _, kv := range md.info {
		if bytes.Contains([]byte(kv.Value), []byte("TestCam")) {
			found = true
		}
	}
	if !found {
		t.Errorf("info = %v, want the camera model", md.info)
	}
}

// riffChunk encodes one RIFF chunk, padded to an even length.
func riffChunk(id string, payload []byte) []byte {
	b := append([]byte(id), binary.LittleEndian.AppendUint32(nil, uint32(len(payload)))...)
	b = append(b, payload...)
	if len(payload)%2 == 1 {
		b = append(b, 0)
	}
	return b
}

func riffFile(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func TestWebPMetadataChunkWalk(t *testing.T) {
	tiff := []byte("II*\x00rest-of-tiff")
	cases := map[string]struct {
		file     []byte
		wantExif []byte
		wantXMP  []byte
	}{
		"odd-sized chunk before metadata": {
			file:     riffFile(riffChunk("JUNK", []byte("abc")), riffChunk("EXIF", tiff), riffChunk("XMP ", []byte("<x/>"))),
			wantExif: tiff,
			wantXMP:  []byte("<x/>"),
		},
		"Exif prefix is stripped": {
			file:     riffFile(riffChunk("EXIF", append([]byte("Exif\x00\x00"), tiff...))),
			wantExif: tiff,
		},
		"oversized chunk is skipped": {
			file:    riffFile(riffChunk("EXIF", make([]byte, maxWebPMetadataChunk+1)), riffChunk("XMP ", []byte("<x/>"))),
			wantXMP: []byte("<x/>"),
		},
		"chunk size past end of file": {
			file: riffFile([]byte("EXIF\xff\xff\xff\x7f")),
		},
		"not a WebP": {
			file: []byte("\xff\xd8\xff\xe0 a JPEG"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			exifData, xmp := webpMetadata(bytes.NewReader(tc.file))
			if !bytes.Equal(exifData, tc.wantExif) {
				t.Errorf("exif = %q, want %q", exifData, tc.wantExif)
			}
			if !bytes.Equal(xmp, tc.wantXMP) {
				t.Errorf("xmp = %q, want %q", xmp, tc.wantXMP)
			}
		})
	}
}

func TestWebPPhotosAreIndexedAndServed(t *testing.T) {
	root := t.TempDir()
	copyFixture(t, "photo.webp", filepath.Join(root, "trip", "sunset.WEBP"))
	copyFixture(t, "alpha.webp", filepath.Join(root, "trip", "logo.webp"))
	if err := os.WriteFile(filepath.Join(root, "trip", "pic.jpg"), plainJPEG(t, 8, 8), 0o644); err != nil {
		t.Fatal(err)
	}

	g, err := New(Config{PhotoRoot: root, ThumbCache: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if n := len(waitForIndex(t, g).Photos); n != 3 {
		t.Fatalf("indexed %d photos, want 3 (two WebP, one JPEG)", n)
	}

	get := func(handler http.HandlerFunc, path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d (%s)", path, rec.Code, rec.Body.String())
		}
		return rec
	}

	if ct := get(g.HandleMedia, "/media/trip/sunset.WEBP").Header().Get("Content-Type"); ct != "image/webp" {
		t.Errorf("original Content-Type = %q, want image/webp", ct)
	}

	// The thumbnail is decoded from the WebP and turned upright per its EXIF.
	thumb, _, err := image.Decode(get(g.HandleThumb, "/thumb/trip/sunset.WEBP").Body)
	if err != nil {
		t.Fatalf("decode thumbnail: %v", err)
	}
	if b := thumb.Bounds(); b.Dx() >= b.Dy() {
		t.Errorf("thumbnail is %dx%d, want portrait (orientation applied)", b.Dx(), b.Dy())
	}

	// Resized downloads are JPEG whatever the source format.
	dl := get(g.HandleDownload, "/download/trip/sunset.WEBP?res=720p")
	if ct := dl.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("download Content-Type = %q, want image/jpeg", ct)
	}

	// Transparent areas become white, not black.
	logo, _, err := image.Decode(get(g.HandlePreview, "/preview/trip/logo.webp").Body)
	if err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	b := logo.Bounds()
	if r, gr, bl, _ := logo.At(b.Min.X+1, b.Min.Y+b.Dy()/2).RGBA(); r < 0xe000 || gr < 0xe000 || bl < 0xe000 {
		t.Errorf("transparent pixel = (%d,%d,%d), want white", r>>8, gr>>8, bl>>8)
	}
	if r, gr, _, _ := logo.At(b.Max.X-2, b.Min.Y+b.Dy()/2).RGBA(); r < 0xc000 || gr > 0x4000 {
		t.Errorf("opaque pixel = (%d,%d), want red", r>>8, gr>>8)
	}
}
