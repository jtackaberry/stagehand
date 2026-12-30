package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/config"
)

// A fragment renders with what a page renders with, so a template doesn't answer one way in a
// page and another in an answer to an action. And one that fails partway is a clean error, not
// half an answer under a 200.
func TestFragment(t *testing.T) {
	w := &Web{base: "/sh", settings: config.WebSettings{Enabled: false}}
	says := templ.ComponentFunc(func(ctx context.Context, out io.Writer) error {
		_, err := fmt.Fprintf(out, "link=%s settings=%t", href(ctx, "/x"), settingsEnabled(ctx))
		return err
	})
	fails := templ.ComponentFunc(func(context.Context, io.Writer) error { return errors.New("broken template") })

	rec := httptest.NewRecorder()
	w.fragment(rec, httptest.NewRequest("POST", "/act", nil), http.StatusOK, part{"#a", "innerMorph", says})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "link=/sh/x settings=false") {
		t.Errorf("got %d %q, want the base path and settings disabled", rec.Code, body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", cc)
	}

	rec = httptest.NewRecorder()
	w.fragment(rec, httptest.NewRequest("POST", "/act", nil), http.StatusOK,
		part{"#a", "innerMorph", says}, part{"#b", "innerMorph", fails})
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "link=") {
		t.Errorf("a failing part: got %d %q, want a 500 with none of the parts", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(errorTitleHeader) == "" {
		t.Error("a failing part has no error title, so the page shows no toast")
	}
}
