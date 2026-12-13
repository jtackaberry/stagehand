# Captured provider responses

These are real responses from the provider APIs, recorded and then manually trimmed. They
exist so the client code can be tested against real-world data.

## What is here

| File | Endpoint |
|---|---|
| `thetvdb/search.json` | `GET /search?query=game%20of%20thrones&type=series` |
| `thetvdb/series_extended.json` | `GET /series/121361/extended?short=true` |
| `thetvdb/episodes.json` | `GET /series/121361/episodes/default?page=0` |
| `thetvdb/updates.json` | `GET /updates?since=<recent>&type=series` |
| `thetvdb/artworks_banners.json` | `GET /series/424536/artworks?type=1` |
| `tvmaze/search.json` | `GET /search/shows?q=game%20of%20thrones` |
| `tvmaze/show.json` | `GET /shows/82?embed=episodes` |
| `tvmaze/alternatelists.json` | `GET /shows/73/alternatelists` |
| `tvmaze/alternatelists_none.json` | `GET /shows/82/alternatelists`, a series with none |
| `tvmaze/updates.json` | `GET /updates/shows?since=day` |
| `tvmaze/lookup.json` | `GET /lookup/shows?thetvdb=121361` |
| `tvmaze/images.json` | `GET /shows/82/images`, one image of each type |

All were captured on 2026-09-07, except the `originalCountry`, `country` and `originalNetwork`
fields of `thetvdb/series_extended.json`, which were added from a capture of the same request on
2026-11-29 when the client started reading them, the two image responses, captured on 2026-12-02, and the
`originalNetwork.tagOptions` and `tags` of `thetvdb/series_extended.json` and the `network` and
`webChannel` of `tvmaze/show.json`, added from captures of the same requests on 2026-12-13. The
TheTVDB one keeps only the fields the client reads.

There is no login fixture, since a real login response contains a working credential, so
tests set a token directly instead.

## Licensing

**TVmaze** licenses its API data under CC BY-SA. Its files may be redistributed with attribution,
which this note provides: the TVmaze data here is from <https://www.tvmaze.com/api> and remains
theirs under that licence.

**TheTVDB** grants no redistribution licence. Its files are therefore kept to minimal excerpts:
two search results rather than twelve, three episodes rather than a hundred and twenty-eight, and
in every case only the fields the client actually reads. They are here to verify the shape of a
response, not to reproduce a catalogue.

Keep it that way. If a new case needs a captured response, trim it to the smallest thing that
demonstrates the behaviour under test.

## Adding or refreshing one

Capture by running the command with `--http-cache` against the live API, then take the response and
trim it by hand. Keep the field names exactly as the service spells them: the point is to test the
code against the service's vocabulary, so renaming a key defeats the exercise.

**Do not put absolute timestamps into a test's expectations.** A captured feed carries real Unix
times, so a test comparing them against the current clock passes the day it is recorded and fails
later for no reason connected to the code. Derive the watermark from the fixture instead, as
`oldestTimestamp` does.

Golden expectation files, which are this program's own normalized output rather than a provider's
response, are a separate matter and are regenerable. They arrive with the reconciliation work that
needs them.
