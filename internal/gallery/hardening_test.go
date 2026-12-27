package gallery

import (
	"context"
	"errors"
	"image"
	"image/color"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain pins renditions to JPEG (no cwebp) so tests are format-deterministic
// whether or not cwebp is installed.
func TestMain(m *testing.M) {
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	os.Exit(m.Run())
}

func TestHandleMediaOnlyServesPhotos(t *testing.T) {
	g, root := newTestGallery(t)
	for name, body := range map[string]string{
		"trip/notes.txt":        "secret notes",
		".env":                  "KEY=value",
		"trip/.private/gps.xmp": "sidecar",
	} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		path string
		want int
	}{
		{"/media/trip/big.jpg", http.StatusOK},
		{"/media/", http.StatusNotFound},               // no root listing
		{"/media/trip/", http.StatusNotFound},          // no folder listing
		{"/media/trip/.private/", http.StatusNotFound}, // no hidden folder listing
		{"/media/trip/notes.txt", http.StatusNotFound},
		{"/media/.env", http.StatusNotFound},
		{"/media/trip/.private/gps.xmp", http.StatusNotFound},
		{"/media/..%2f..%2fetc%2fpasswd", http.StatusNotFound},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		g.HandleMedia(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

// referenceOrient is the original per-pixel At/Set implementation, kept as an
// oracle for the faster Pix-based transforms.
func referenceOrient(src *image.RGBA, o int) *image.RGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	at := func(x, y int) color.Color { return src.At(src.Rect.Min.X+x, src.Rect.Min.Y+y) }
	flipH := func(s *image.RGBA) *image.RGBA { return referenceOrient(s, 2) }
	switch o {
	case 2, 3, 4:
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				switch o {
				case 2:
					dst.Set(w-1-x, y, at(x, y))
				case 3:
					dst.Set(w-1-x, h-1-y, at(x, y))
				case 4:
					dst.Set(x, h-1-y, at(x, y))
				}
			}
		}
		return dst
	case 6, 8:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				if o == 6 {
					dst.Set(h-1-y, x, at(x, y))
				} else {
					dst.Set(y, w-1-x, at(x, y))
				}
			}
		}
		return dst
	case 5:
		return flipH(referenceOrient(src, 6))
	case 7:
		return flipH(referenceOrient(src, 8))
	default:
		return src
	}
}

func TestApplyOrientationMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	// A non-zero origin exercises the Rect.Min offset handling.
	src := image.NewRGBA(image.Rect(3, 5, 3+7, 5+4))
	rng.Read(src.Pix)

	for o := 1; o <= 8; o++ {
		got := toRGBA(applyOrientation(src, o))
		want := referenceOrient(src, o)
		if got.Rect.Dx() != want.Rect.Dx() || got.Rect.Dy() != want.Rect.Dy() {
			t.Fatalf("orientation %d: size %v, want %v", o, got.Rect.Size(), want.Rect.Size())
		}
		for y := 0; y < want.Rect.Dy(); y++ {
			for x := 0; x < want.Rect.Dx(); x++ {
				g := got.RGBAAt(got.Rect.Min.X+x, got.Rect.Min.Y+y)
				w := want.RGBAAt(want.Rect.Min.X+x, want.Rect.Min.Y+y)
				if g != w {
					t.Fatalf("orientation %d: pixel (%d,%d) = %v, want %v", o, x, y, g, w)
				}
			}
		}
	}
}

func TestAttachmentHeader(t *testing.T) {
	if got, want := attachment("beach.jpg"), "attachment; filename=beach.jpg"; got != want {
		t.Errorf("attachment(ascii) = %q, want %q", got, want)
	}
	if got, want := attachment(`my "best" shot.jpg`), `attachment; filename="my \"best\" shot.jpg"`; got != want {
		t.Errorf("attachment(quotes) = %q, want %q", got, want)
	}
	if got, want := attachment("café.jpg"), "attachment; filename*=utf-8''caf%C3%A9.jpg"; got != want {
		t.Errorf("attachment(non-ascii) = %q, want %q", got, want)
	}
}

func TestHandleDownloadUnicodeFilename(t *testing.T) {
	g, root := newTestGallery(t)
	if err := os.WriteFile(filepath.Join(root, "café.jpg"), plainJPEG(t, 10, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	g.HandleDownload(rec, httptest.NewRequest(http.MethodGet, "/download/caf%C3%A9.jpg", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got, want := rec.Header().Get("Content-Disposition"), "attachment; filename*=utf-8''caf%C3%A9.jpg"; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
}

func TestFlightGroupDedupesConcurrentCalls(t *testing.T) {
	var f flightGroup
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})

	const n = 20
	var wg sync.WaitGroup
	results := make([]rendition, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _ = f.do(context.Background(), "k", func(context.Context) (rendition, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return rendition{data: []byte("img"), ext: "jpg"}, nil
			})
		}(i)
	}
	<-started
	time.Sleep(50 * time.Millisecond) // let the other callers join the flight
	close(release)
	wg.Wait()

	if c := calls.Load(); c != 1 {
		t.Errorf("render ran %d times, want 1", c)
	}
	for i, r := range results {
		if string(r.data) != "img" {
			t.Errorf("caller %d got %q", i, r.data)
		}
	}
}

func TestFlightGroupFollowerRetriesWhenLeaderCanceled(t *testing.T) {
	var f flightGroup
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderIn := make(chan struct{})

	leaderErr := make(chan error, 1)
	go func() {
		_, err := f.do(leaderCtx, "k", func(ctx context.Context) (rendition, error) {
			close(leaderIn)
			<-ctx.Done()
			return rendition{}, ctx.Err()
		})
		leaderErr <- err
	}()
	<-leaderIn

	followerRes := make(chan rendition, 1)
	go func() {
		r, _ := f.do(context.Background(), "k", func(context.Context) (rendition, error) {
			return rendition{data: []byte("ok")}, nil
		})
		followerRes <- r
	}()
	time.Sleep(20 * time.Millisecond) // follower is now waiting on the leader
	cancelLeader()

	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Errorf("leader err = %v, want context.Canceled", err)
	}
	select {
	case r := <-followerRes:
		if string(r.data) != "ok" {
			t.Errorf("follower got %q, want it to retry and render", r.data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower never completed")
	}
}

func TestDecodeLimiterGivesUpWhenCanceled(t *testing.T) {
	l := newDecodeLimiter(1)
	if err := l.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire on full limiter = %v, want DeadlineExceeded", err)
	}
	l.release()
	if err := l.acquire(context.Background()); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
}

func TestConcurrentThumbRequestsAllSucceed(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "big.jpg"), plainJPEG(t, 4000, 3000), 0o644); err != nil {
		t.Fatal(err)
	}
	g, err := New(Config{PhotoRoot: root, ThumbCache: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatal(err)
	}
	waitForIndex(t, g)

	var wg sync.WaitGroup
	codes := make([]int, 12)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			g.HandleThumb(rec, httptest.NewRequest(http.MethodGet, "/thumb/big.jpg", nil))
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("request %d: status %d", i, c)
		}
	}
	entries, _ := os.ReadDir(g.thumbDir)
	if len(entries) != 1 {
		t.Errorf("cache has %d files, want 1", len(entries))
	}
}

func TestCloseStopsRescans(t *testing.T) {
	g, _ := newTestGallery(t)
	waitForIndex(t, g)
	g.Close()
	g.Close() // idempotent
	if err := g.Rescan(); err != nil {
		t.Errorf("Rescan after Close = %v, want nil no-op", err)
	}
}
