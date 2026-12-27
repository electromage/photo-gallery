package gallery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeExiftool puts an executable shell script named exiftool first on PATH.
func fakeExiftool(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake exiftool needs a POSIX shell")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "exiftool"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeAnswering answers each request with JSON naming the file and Model=Fake.
// If $FAKE_STATE doesn't exist yet, the process creates it and dies on its
// request number $FAKE_DIE_AT (so only the first instance crashes).
const fakeAnswering = `count=0; file=
while IFS= read -r line; do
  case "$line" in
    -execute)
      count=$((count+1))
      if [ -n "$FAKE_DIE_AT" ] && [ ! -e "$FAKE_STATE" ] && [ "$count" -eq "$FAKE_DIE_AT" ]; then
        touch "$FAKE_STATE"; exit 1
      fi
      printf '[{"SourceFile":"%s","Model":"Fake"}]\n{ready}\n' "$file" ;;
    -j|-stay_open|True|False) ;;
    *) file=$line ;;
  esac
done
`

func writeJPEGs(t *testing.T, dir string, n int) []string {
	t.Helper()
	var paths []string
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, string(rune('a'+i))+".jpg")
		if err := os.WriteFile(p, plainJPEG(t, 8, 8), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	return paths
}

func TestExiftoolRunnerReadsMetadata(t *testing.T) {
	fakeExiftool(t, fakeAnswering)
	files := writeJPEGs(t, t.TempDir(), 3)
	et, err := startExiftool()
	if err != nil {
		t.Fatal(err)
	}
	defer et.close()
	res, err := et.extract(context.Background(), append(files, "relative.jpg", "/x\n-if\n1.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 5 {
		t.Fatalf("got %d results, want 5", len(res))
	}
	for _, r := range res[:3] {
		if r.Err != nil || fmStr(r, "Model") != "Fake" {
			t.Errorf("%s: err=%v fields=%v", r.File, r.Err, r.Fields)
		}
	}
	for _, r := range res[3:] {
		if !errors.Is(r.Err, errUnsafeArgPath) {
			t.Errorf("%q: err=%v, want errUnsafeArgPath (never sent to exiftool)", r.File, r.Err)
		}
	}
}

func TestExiftoolRunnerDetectsDeadProcess(t *testing.T) {
	fakeExiftool(t, fakeAnswering)
	t.Setenv("FAKE_DIE_AT", "2")
	t.Setenv("FAKE_STATE", filepath.Join(t.TempDir(), "died"))
	files := writeJPEGs(t, t.TempDir(), 4)
	et, err := startExiftool()
	if err != nil {
		t.Fatal(err)
	}
	defer et.close()

	done := make(chan struct{})
	var res []exifResult
	go func() { res, err = et.extract(context.Background(), files); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("extract hung after exiftool died (the go-exiftool bug this runner replaces)")
	}
	if !errors.Is(err, errExiftoolDied) || len(res) != 1 {
		t.Fatalf("got %d results, err=%v; want 1 result and errExiftoolDied", len(res), err)
	}
}

func TestExiftoolRunnerKillsHungProcess(t *testing.T) {
	fakeExiftool(t, "exec sleep 600\n")
	old := exifFileTimeout
	exifFileTimeout = 200 * time.Millisecond
	t.Cleanup(func() { exifFileTimeout = old })

	et, err := startExiftool()
	if err != nil {
		t.Fatal(err)
	}
	defer et.close()
	start := time.Now()
	_, err = et.extract(context.Background(), writeJPEGs(t, t.TempDir(), 1))
	if !errors.Is(err, errExiftoolHung) {
		t.Fatalf("err = %v, want errExiftoolHung", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s to give up", time.Since(start))
	}
}

func TestExiftoolRunnerHonorsCancel(t *testing.T) {
	fakeExiftool(t, "exec sleep 600\n")
	et, err := startExiftool()
	if err != nil {
		t.Fatal(err)
	}
	defer et.close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err = et.extract(ctx, writeJPEGs(t, t.TempDir(), 1))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %s to stop after cancel", time.Since(start))
	}
}

func TestRescanRestartsExiftoolAndKeepsFullMetadata(t *testing.T) {
	fakeExiftool(t, fakeAnswering)
	t.Setenv("FAKE_DIE_AT", "3") // the first process crashes on its 3rd file
	t.Setenv("FAKE_STATE", filepath.Join(t.TempDir(), "died"))
	root := t.TempDir()
	writeJPEGs(t, root, 6)

	g, err := New(Config{PhotoRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	state := waitForIndex(t, g)
	if len(state.Photos) != 6 {
		t.Fatalf("indexed %d photos, want 6", len(state.Photos))
	}
	for _, p := range state.Photos {
		found := false
		for _, kv := range p.Info {
			if strings.Contains(kv.Value, "Fake") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s has no exiftool metadata (fell back to the built-in reader): %v", p.MediaPath, p.Info)
		}
	}
}

func TestRealExiftoolIfInstalled(t *testing.T) {
	et, err := startExiftool()
	if err != nil {
		t.Skip("exiftool not installed")
	}
	defer et.close()
	res, err := et.extract(context.Background(), writeJPEGs(t, t.TempDir(), 2))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Err != nil || fmInt(r, "ImageWidth") != 8 {
			t.Errorf("%s: err=%v ImageWidth=%v", r.File, r.Err, r.Fields["ImageWidth"])
		}
	}
	// Killing the real process must surface as an error, not a hang.
	et.kill()
	done := make(chan error, 1)
	go func() { _, err := et.extract(context.Background(), writeJPEGs(t, t.TempDir(), 1)); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("extract on a killed exiftool succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("extract hung on a killed exiftool")
	}
}
