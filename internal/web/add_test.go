package web

import (
	"net/url"
	"testing"

	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/tv"
)

// The form's options mean what the command line's mean, and each one that's refused is named
// by field, so the page can put the message beside it.
func TestAddFormRequest(t *testing.T) {
	good := addFormFrom(url.Values{"provider": {"tvmaze"}, "id": {"82"}, "catalogue": {"aired"}, "quality": {"uhd"},
		"identifier": {""}, "audio": {"en, original"}})
	req, ok := good.request()
	if !ok || req.Catalogue != library.CatalogueAired || req.Subscription.Quality != tv.QualityUHD ||
		req.Subscription.Identifier != "" || len(req.Subscription.Audio) != 2 || !req.Subscription.WarnConflicts {
		t.Errorf("good form: %+v, %v, %v", req, ok, good.Errors)
	}

	bad := addFormFrom(url.Values{"provider": {"tvmaze"}, "id": {"82"}, "catalogue": {"some"}, "quality": {"8K"},
		"identifier": {"sometimes"}, "audio": {"klingon9"}})
	if _, ok := bad.request(); ok {
		t.Fatal("a form of nonsense was accepted")
	}
	for _, field := range []string{"catalogue", "quality", "identifier", "audio"} {
		if bad.Errors[field] == "" {
			t.Errorf("no message for %s: %v", field, bad.Errors)
		}
	}
}
