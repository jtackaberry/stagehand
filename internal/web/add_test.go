package web

import (
	"net/url"
	"testing"

	"go.urandom.ca/stagehand/internal/library"
)

// The form's options mean what the command line's mean, and each one that's refused is named
// by field, so the page can put the message beside it.
func TestAddFormRequest(t *testing.T) {
	good := addFormFrom(url.Values{"provider": {"tvmaze"}, "id": {"82"}, "catalogue": {"aired"},
		"resolutions": {"", "uhd", "HD"}, "dynamic_range": {"", "SDR"},
		"identifier": {""}, "audio": {"en, original"}})
	req, ok := good.request()
	if !ok || req.Catalogue != library.CatalogueAired || req.Subscription.Resolutions.String() != "UHD,HD" ||
		req.Subscription.DynamicRange.String() != "SDR" ||
		req.Subscription.Identifier != "" || len(req.Subscription.Audio) != 2 || !req.Subscription.WarnConflicts {
		t.Errorf("good form: %+v, %v, %v", req, ok, good.Errors)
	}

	bad := addFormFrom(url.Values{"provider": {"tvmaze"}, "id": {"82"}, "catalogue": {"some"}, "resolutions": {"8K"}, "dynamic_range": {""},
		"identifier": {"sometimes"}, "audio": {"klingon9"}})
	if _, ok := bad.request(); ok {
		t.Fatal("a form of nonsense was accepted")
	}
	for _, field := range []string{"catalogue", "resolutions", "dynamic_range", "identifier", "audio"} {
		if bad.Errors[field] == "" {
			t.Errorf("no message for %s: %v", field, bad.Errors)
		}
	}
}
