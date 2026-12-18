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

// Make these my defaults has nothing to do when the boxes are the saved lists. The boxes can't
// say which comes first, so a saved list in another order is the same.
func TestAddFormDefaultsSaved(t *testing.T) {
	saved := library.UserRange{Resolutions: tv.Resolutions{tv.ResolutionHD, tv.ResolutionUHD},
		DynamicRange: tv.DynamicRanges{tv.DynamicRangeHDR, tv.DynamicRangeSDR}}
	for _, tc := range []struct {
		name         string
		res, dynamic []string
		want         bool
	}{
		{"same", []string{"UHD", "HD"}, []string{"HDR", "SDR"}, true},
		{"one more resolution", []string{"UHD", "HD", "SD"}, []string{"HDR", "SDR"}, false},
		{"one fewer dynamic range", []string{"UHD", "HD"}, []string{"SDR"}, false},
		{"swapped, not the same size", []string{"UHD", "SD"}, []string{"HDR", "SDR"}, false},
	} {
		f := addForm{Resolutions: tc.res, DynamicRange: tc.dynamic, Saved: saved}
		if got := f.defaultsSaved(); got != tc.want {
			t.Errorf("%s: saved = %v, want %v", tc.name, got, tc.want)
		}
	}
}
