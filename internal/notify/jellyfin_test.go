package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// Changed directories are reported under Jellyfin's view of the library, and no list at all
// means a full scan. Both go under the server's base path, with the key.
func TestJellyfinUpdateLibrary(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != `MediaBrowser Token="key"` {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(body))
		rw.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	j, err := NewJellyfin(JellyfinOptions{URL: srv.URL + "/jf/", APIKey: "key",
		LocalTVDir: "/data/tv", JellyfinTVDir: "/media/tv"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := j.UpdateLibrary(ctx, []string{"/data/tv/Some_Show", "/data/tvold/Other"}); err != nil {
		t.Fatal(err)
	}
	if err := j.UpdateLibrary(ctx, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /jf/Library/Media/Updated {"Updates":[{"Path":"/media/tv/Some_Show","UpdateType":"Modified"},` +
			`{"Path":"/data/tvold/Other","UpdateType":"Modified"}]}`,
		"POST /jf/Library/Refresh ",
	}
	if !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}
