package main

import (
	"bufio"
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/electromage/photo-gallery/internal/gallery"
)

func main() {
	// Load a .env file (if present) before reading configuration. Real environment
	// variables always win over .env, so container/systemd settings override it.
	loadDotEnv(getenv("GALLERY_ENV_FILE", ".env"))

	photoRoot := getenv("PHOTO_ROOT", "./photos")
	addr := getenv("ADDR", ":8080")
	cachePath := getenv("GALLERY_CACHE", "gallery-cache.gob")
	thumbCache := getenv("THUMB_CACHE", "gallery-thumbs")
	refreshInterval := durationEnv("GALLERY_REFRESH", 2*time.Minute)

	downloadSizes, err := gallery.ParseDownloadSizes(getenv("DOWNLOAD_SIZES", ""))
	if err != nil {
		log.Printf("invalid DOWNLOAD_SIZES, using defaults: %v", err)
		downloadSizes = nil
	}

	app, err := gallery.New(gallery.Config{
		PhotoRoot:      photoRoot,
		CachePath:      cachePath,
		ThumbCache:     thumbCache,
		WarmCache:      boolEnv("WARM_CACHE", false),
		Title:          getenv("SITE_TITLE", "Photo Gallery"),
		Domain:         getenv("SITE_DOMAIN", ""),
		Footer:         getenv("SITE_FOOTER", ""),
		ThumbHeight:    intEnv("THUMB_HEIGHT", 0),
		ThumbQuality:   intEnv("THUMB_QUALITY", 0),
		PreviewMax:     intEnv("PREVIEW_MAX", 0),
		PreviewQuality: intEnv("PREVIEW_QUALITY", 0),
		DownloadSizes:  downloadSizes,
	})
	if err != nil {
		log.Fatalf("unable to index photos: %v", err)
	}

	// Stop on SIGINT (Ctrl-C) or SIGTERM (docker stop, systemctl stop).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if refreshInterval > 0 {
		go func() {
			ticker := time.NewTicker(refreshInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := app.Rescan(); err != nil {
						log.Printf("background rescan failed: %v", err)
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	server := &http.Server{
		Addr:    addr,
		Handler: securityHeaders(routes(app)),
		// Bound how long a client may take to send request headers, so slow or
		// stalled connections (slowloris) can't pile up. There is deliberately no
		// WriteTimeout: it would cut off large original downloads on slow links.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("photo gallery listening on %s and serving %s", addr, photoRoot)
		serveErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		app.Close()
		log.Fatal(err) // e.g. the port is already in use
	case <-ctx.Done():
	}

	log.Printf("shutting down")
	stop() // a second signal now terminates immediately
	// Stop indexing first, right away: under systemd the exiftool helper gets the
	// same SIGTERM, and a rescan must not carry on (and save) without it. Requests
	// don't use exiftool, so they can keep draining afterwards.
	app.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown incomplete: %v", err)
	}
}

func routes(app *gallery.Gallery) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/media/", app.HandleMedia)
	mux.HandleFunc("/thumb/", app.HandleThumb)
	mux.HandleFunc("/preview/", app.HandlePreview)
	mux.HandleFunc("/download/", app.HandleDownload)
	mux.HandleFunc("/albums/", app.HandleAlbum)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/", app.HandleIndex)
	return mux
}

// securityHeaders adds response headers that cost nothing for a public gallery:
// no MIME sniffing, no framing by other sites (clickjacking), and no full URLs
// (which carry search terms) leaked to other origins in the Referer header.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "frame-ancestors 'self'")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// loadDotEnv reads KEY=VALUE lines from a .env file into the environment. Missing
// files are ignored. Blank lines and lines starting with '#' are skipped, an
// optional leading "export " is allowed, and surrounding quotes are stripped.
// Existing environment variables are never overwritten.
func loadDotEnv(path string) {
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" {
			continue
		}
		if _, ok := os.LookupEnv(key); ok {
			continue // real environment wins
		}
		os.Setenv(key, unquote(strings.TrimSpace(line[eq+1:])))
	}
}

// intEnv reads an integer environment variable, falling back on empty/invalid input.
func intEnv(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
		log.Printf("invalid %s value %q, using default", key, v)
	}
	return fallback
}

// boolEnv reads a boolean environment variable (1/true/yes/on, case-insensitive).
func boolEnv(key string, fallback bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

// unquote strips a single matching pair of surrounding single or double quotes.
func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func durationEnv(key string, fallback time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		duration, err := time.ParseDuration(value)
		if err == nil {
			return duration
		}
		log.Printf("invalid %s value %q, using %s", key, value, fallback)
	}
	return fallback
}
