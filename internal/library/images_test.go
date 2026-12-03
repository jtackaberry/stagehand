package library

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
)

// A banner in a wanted language wins over a better-rated one in another, and one in no
// language comes between the two.
func TestChooseBanner(t *testing.T) {
	jpn := provider.Artwork{URL: "jpn", Language: "jpn", Score: 100000}
	eng := provider.Artwork{URL: "eng", Language: "eng"}
	ita := provider.Artwork{URL: "ita", Language: "ita", Score: 50}
	none := provider.Artwork{URL: "none"}
	engBetter := provider.Artwork{URL: "eng-better", Language: "eng", Score: 10}
	for _, tc := range []struct {
		name    string
		banners []provider.Artwork
		langs   []string
		want    string
	}{
		{"configured language first", []provider.Artwork{jpn, eng}, []string{"eng", "jpn"}, "eng"},
		{"then the original language", []provider.Artwork{ita, jpn}, []string{"eng", "jpn"}, "jpn"},
		{"no language before a foreign one", []provider.Artwork{ita, none}, []string{"eng"}, "none"},
		{"best rated within a language", []provider.Artwork{eng, engBetter}, []string{"eng"}, "eng-better"},
		{"listed first among equals", []provider.Artwork{none, {URL: "none-2"}}, []string{"eng"}, "none"},
		{"anything rather than nothing", []provider.Artwork{ita}, []string{"eng"}, "ita"},
		{"none at all", nil, []string{"eng"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := chooseBanner(tc.banners, tc.langs)
			if got.URL != tc.want || ok != (tc.want != "") {
				t.Errorf("chose %q (%v), want %q", got.URL, ok, tc.want)
			}
		})
	}
}

// bannerProvider is a fake provider that offers banners, counting the requests for them.
type bannerProvider struct {
	*fakeProvider
	mu      sync.Mutex
	banners []provider.Artwork
	listed  int
}

func (b *bannerProvider) Banners(context.Context, string) ([]provider.Artwork, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listed++
	return b.banners, nil
}

// Artwork is cached when a series is added. A refresh fetches the poster again only when its
// URL has changed, and looks for a banner only while the series has none.
func TestImagesCached(t *testing.T) {
	lib, fp, st := setup(t)
	// Real image bytes, since anything else is refused as not an image.
	gif := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if r.URL.Path == "/broken" {
			w.Write([]byte("<html>not found, honestly</html>"))
			return
		}
		w.Write(gif)
	}))
	t.Cleanup(srv.Close)
	bp := &bannerProvider{fakeProvider: fp}
	lib.providers = fakeProviders{bp}
	lib.opts.Images = srv.Client()

	s := show("1", "Some Show")
	s.Poster = srv.URL + "/poster-1"
	fp.series["1"] = s
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1"}).Value(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	urls := func() map[store.ImageKind]string {
		t.Helper()
		u, err := st.SeriesImageURLs(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	if u := urls(); u[store.ImagePoster] != srv.URL+"/poster-1" || len(u) != 1 || bp.listed != 1 {
		t.Fatalf("after adding: images %v, banners listed %d times, want the poster and one listing", u, bp.listed)
	}

	// The banner turns up, and the poster's URL hasn't changed.
	bp.banners = []provider.Artwork{{URL: srv.URL + "/banner"}}
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if u := urls(); u[store.ImageBanner] != srv.URL+"/banner" || hits["/poster-1"] != 1 {
		t.Errorf("after refreshing: images %v, poster fetched %d times, want the banner and one fetch", u, hits["/poster-1"])
	}

	// Once there's a banner it isn't looked for again, and a new poster replaces the old.
	// One that isn't an image is refused, leaving what was cached.
	s.Poster = srv.URL + "/poster-2"
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	s.Poster = srv.URL + "/broken"
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if u := urls(); u[store.ImagePoster] != srv.URL+"/poster-2" || bp.listed != 2 {
		t.Errorf("images %v, banners listed %d times, want the second poster and two listings", u, bp.listed)
	}
}
