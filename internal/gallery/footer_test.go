package gallery

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func renderHome(t *testing.T, footer string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.jpg"), plainJPEG(t, 8, 8), 0o644); err != nil {
		t.Fatal(err)
	}
	g, err := New(Config{PhotoRoot: root, Footer: footer})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	waitForIndex(t, g)
	rec := httptest.NewRecorder()
	g.HandleIndex(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	return rec.Body.String()
}

func TestFooterShowsEscapedTextWithYear(t *testing.T) {
	body := renderHome(t, "© {year} Matt <b>Blank</b>")
	want := "© " + strconv.Itoa(time.Now().Year()) + " Matt &lt;b&gt;Blank&lt;/b&gt;"
	if n := strings.Count(body, want); n != 2 {
		t.Errorf("footer text appears %d times, want 2 (page footer and viewer)", n)
	}
	if !strings.Contains(body, `<footer class="site-footer">`) {
		t.Error("missing page footer")
	}
}

func TestNoFooterByDefault(t *testing.T) {
	body := renderHome(t, "")
	if strings.Contains(body, `<footer`) || strings.Contains(body, `class="v-footer"`) {
		t.Error("footer rendered without SITE_FOOTER")
	}
}
