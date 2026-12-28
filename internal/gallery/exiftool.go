package gallery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// exifTool drives one long-running `exiftool -stay_open` process, sending it one
// file per request and reading back its JSON (-j) output.
//
// It replaces github.com/barasher/go-exiftool, which merges the process's output
// into an io.Pipe that is never closed: if exiftool dies, the next read blocks
// forever, wedging every later rescan (and shutdown, which waits for them). Here
// stdout is a real pipe, so a dead process reads as EOF, and a watchdog kills the
// process when a file takes too long or the caller's context is canceled, which
// unblocks the read. The protocol and output are the same as the library's.
//
// An exifTool is not safe for concurrent use; the gallery only uses it with
// rescanMu held.
type exifTool struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Scanner
	exited chan struct{} // closed once the process has exited
}

// exifResult is exiftool's output for one file. Err is a per-file problem; the
// caller falls back to the built-in reader for that file.
type exifResult struct {
	File   string
	Fields map[string]any
	Err    error
}

var (
	errExiftoolDied   = errors.New("exiftool exited unexpectedly")
	errExiftoolHung   = errors.New("exiftool stopped responding")
	errExiftoolDesync = errors.New("exiftool output too large; restarting to resync")
	errUnsafeArgPath  = errors.New("path can't be passed to exiftool safely")
)

// exifFileTimeout bounds how long one file may take before exiftool is presumed
// hung and killed. Normal files take milliseconds, even on slow storage.
var exifFileTimeout = 30 * time.Second

// readyToken terminates exiftool's response to each -execute.
var readyToken = []byte("{ready}\n")

func startExiftool() (*exifTool, error) {
	bin, err := exec.LookPath("exiftool")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, "-stay_open", "True", "-@", "-")
	// stderr is discarded (nil = /dev/null): per-file problems also appear as
	// Error/Warning fields in the JSON on stdout.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	e := &exifTool{cmd: cmd, stdin: stdin, out: bufio.NewScanner(stdout), exited: make(chan struct{})}
	e.out.Buffer(make([]byte, 128<<10), 16<<20)
	e.out.Split(splitReady)
	go func() {
		_ = cmd.Wait()
		close(e.exited)
	}()
	return e, nil
}

func splitReady(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.Index(data, readyToken); i >= 0 {
		return i + len(readyToken), data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return 0, nil, nil
}

// extract returns exiftool's metadata for files, in order. If the process fails
// partway (it died, hung, was canceled via ctx, or its output desynced), extract
// returns the results so far together with an error; the exifTool is then
// unusable and the caller should close it and continue with a new one from
// files[len(results):].
func (e *exifTool) extract(ctx context.Context, files []string) ([]exifResult, error) {
	var timedOut atomic.Bool
	progress := make(chan struct{}, 1)
	finished := make(chan struct{})
	defer close(finished)
	timeout := exifFileTimeout // read once: the watchdog may outlive this call briefly
	go func() {                // watchdog
		t := time.NewTimer(timeout)
		defer t.Stop()
		for {
			select {
			case <-finished:
				return
			case <-e.exited:
				return
			case <-ctx.Done():
				e.kill()
				return
			case <-t.C:
				timedOut.Store(true)
				e.kill()
				return
			case <-progress:
				t.Reset(timeout)
			}
		}
	}()
	failure := func() error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case timedOut.Load():
			return errExiftoolHung
		default:
			return errExiftoolDied
		}
	}

	results := make([]exifResult, 0, len(files))
	for _, f := range files {
		select {
		case progress <- struct{}{}:
		default:
		}
		r := exifResult{File: f}

		// exiftool reads one argument per line, so a path containing a line break
		// would inject arbitrary options (some of which evaluate Perl, e.g. -if),
		// and a relative path starting with "-" would be read as an option.
		if strings.ContainsAny(f, "\r\n") || !filepath.IsAbs(f) {
			r.Err = errUnsafeArgPath
			results = append(results, r)
			continue
		}
		if fi, err := os.Stat(f); err != nil || fi.IsDir() {
			if err == nil {
				err = fmt.Errorf("%s is a directory", f)
			}
			r.Err = err
			results = append(results, r)
			continue
		}

		if _, err := fmt.Fprintf(e.stdin, "-j\n%s\n-execute\n", f); err != nil {
			return results, failure()
		}
		if !e.out.Scan() {
			if errors.Is(e.out.Err(), bufio.ErrTooLong) {
				// This file's output is unusable and the stream is out of sync.
				r.Err = e.out.Err()
				results = append(results, r)
				e.kill()
				return results, errExiftoolDesync
			}
			return results, failure()
		}
		var parsed []map[string]any
		if err := json.Unmarshal(e.out.Bytes(), &parsed); err != nil || len(parsed) == 0 {
			r.Err = fmt.Errorf("unparseable exiftool output for %s", f)
		} else {
			r.Fields = parsed[0]
		}
		results = append(results, r)
	}
	return results, nil
}

func (e *exifTool) kill() { _ = e.cmd.Process.Kill() }

// close asks exiftool to exit, killing it if it doesn't within a moment.
func (e *exifTool) close() {
	select {
	case <-e.exited:
		return
	default:
	}
	_, _ = io.WriteString(e.stdin, "-stay_open\nFalse\n-execute\n")
	_ = e.stdin.Close()
	select {
	case <-e.exited:
	case <-time.After(2 * time.Second):
		e.kill()
		<-e.exited
	}
}
