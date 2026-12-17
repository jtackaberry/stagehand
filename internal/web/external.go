package web

import "net/url"

// Links to a series in catalogues outside Stagehand. The ids come from the manager, which only
// passes on ones shaped like ids (tt and digits, digits), and are escaped here regardless.

// imdbURL is a series' page on IMDb.
func imdbURL(id string) string {
	return "https://www.imdb.com/title/" + url.PathEscape(id) + "/"
}

// theTVDBURL is a series' page on TheTVDB. That site's own address for a series is its name
// (thetvdb.com/series/some-name), which an id alone can't make, but its dereferrer redirects
// from the id to it.
func theTVDBURL(id string) string {
	return "https://thetvdb.com/dereferrer/series/" + url.PathEscape(id)
}
