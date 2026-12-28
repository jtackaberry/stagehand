# Stagehand

Stagehand follows TV series, finds their episodes on Easynews, downloads them, checks that
each file is what it claims to be, and files it in your library under a consistent name.

The web interface is how it's meant to be used day to day. The CLI drives the same logic
directly, which is handy for setting things up, poking at a problem, or downloading something
right now. This README covers the CLI's common tasks. Every command has `--help` with the
details.

## Getting started

Build with `make`, which leaves a `stagehand` binary at the project root.

Configuration lives in `~/.config/stagehand/*.yaml`. `example.yaml` lists every setting with
its default. At minimum you'll want:

```yaml
misc:
  tvdir: /data/tv              # where the library lives
providers:
  enabled: [thetvdb, tvmaze]
  thetvdb:
    pin: "..."
searchers:
  enabled: [easynews]
  easynews:
    username: "..."
    password: "..."
```

The database is `~/.local/share/stagehand/db.sqlite`. The CLI never migrates it on its own,
so create it or bring it up to date first:

- Create or upgrade the database: `stagehand db migrate`
- Check what's in it: `stagehand db status`
- Take a backup (a timestamped file beside the database, or `-o path`): `stagehand db backup`

## Running Stagehand

`stagehand run` (or plain `stagehand`) is the long-running process. It checks for new episodes
at startup and at each of `searchers.hours` (4, 11, 16 and 21 by default, at a random minute),
syncs metadata from the providers once a day, downloads what the checks find, resumes downloads
interrupted last time, and tells the notifiers what arrived. Only one can run per database.

- Run it: `stagehand run`
- Do one round and exit: `stagehand run --once` (`--force` also searches episodes searched in
  the last `searchers.results_ttl`)
- Check now, from another terminal: `kill -HUP <pid>`. Sync metadata now: `kill -USR1 <pid>`.

Changes made with `config set` reach a running `stagehand run` within a minute or two. Changes
to the configuration file need a restart.

## Notifications

When downloads finish, enabled notifiers (`notifiers.enabled`: `kodi`, `jellyfin`, `email`) hear about it
once per batch. Kodi rescans the series' directories (or everything, without
`notifiers.kodi.individual`) and shows a toast. Jellyfin is told which series directories
changed, and gets to them once they've been quiet for a bit. Email sends a list of what arrived.

- Send a test notification: `stagehand notify test`, or `--notifier kodi` for one
- Ask Kodi and Jellyfin to rescan a series, as a download would: `stagehand notify library-update --series 3`

## Conventions

- **Series** are named by their number from `series list`, or by provider id, such as
  `thetvdb:424536` or `tvmaze:82`.
- **Episode codes** select one or more episodes:
  - one episode: `s01e05`, `1x05`
  - a whole season: `s02`
  - a range: `s01e05-08`, `s01e05-s02e03`
  - episodes that aired on a date: `2026-09-05`
  - a range of air dates: `2026-09-01..2026-09-30`
  - several at once, comma-separated: `s01e01,s01e03`
- **Output:** add `--json` to most commands for machine-readable output.
- **Logging:** `-v` shows debug logs, and `-vv` shows trace logs.
- **Overriding settings:** `--set key=value` overrides a setting for one command, and
  `STAGEHAND_MISC_TVDIR=/tmp/tv`-style environment variables do the same for a shell session.
  For example, to download somewhere other than your real library while testing:
  `STAGEHAND_MISC_TVDIR=/data/tmp/tv stagehand download 3 s02e05`

## Series

- Find a series on the providers: `stagehand provider search "Frieren"`
- Add by name, wanting only new episodes: `stagehand series add "Frieren: Beyond Journey's End"`
- Add by provider id: `stagehand series add thetvdb:424536`
- Add and want the whole back catalogue: `stagehand series add thetvdb:424536 --catalogue aired`
- Add a daily show whose releases are named by date: `stagehand series add tvmaze:<id> --identifier date`
- List subscriptions: `stagehand series list`
- Show a series' settings, including its resolved audio preference: `stagehand series show 3`
- Change the resolutions it accepts, most preferred first: `stagehand series set 3 resolutions=UHD,HD`
- Accept only standard dynamic range: `stagehand series set 3 dynamic_range=SDR` (from `DV`, `HDR10+`,
  `HDR` and `SDR`). A new series starts from your `defaults.resolutions` and
  `defaults.dynamic_range` (`config set defaults.dynamic_range HDR,SDR`), unless `series add` is
  given `--resolutions` or `--dynamic-range`. Two things adjust the resolutions for the series
  at hand: SD is added for one that premiered before 2000, and UHD is excluded for talk, news,
  reality and game shows.
- Prefer an English dub, falling back to the original audio: `stagehand series set 3 audio=en,original`
- Search under other spellings: `stagehand series set 3 "search_string=Sousou no Frieren,Frieren"`
- Pause, so nothing is searched or downloaded: `stagehand series set 3 paused=true`
- Re-fetch metadata from the providers: `stagehand series refresh 3`, or `--all` for every series
- Refresh only what the providers report as changed, as the daily sync does: `stagehand series sync`
- Unsubscribe (files on disk are left alone): `stagehand series rm 3`

## Episodes

A wanted episode has status `need`. It's searched for once it has aired. `forced` wants it
regardless of air date. `ignore` means never, and `none` is undecided: it becomes `need` when it
airs.

- List a series' episodes: `stagehand episodes list 3`
- List everything wanted, across all series: `stagehand episodes list --needed`
- Show one in detail: `stagehand episodes show 3 s02e05`
- Want a season: `stagehand episodes status 3 s02 need`
- Want one now, aired or not: `stagehand episodes force 3 s02e10`
- Stop wanting some: `stagehand episodes status 3 s01e01-04 ignore`
- Mark one as already had: `stagehand episodes status 3 s01e05 have`
- Delete downloaded files and stop wanting the episodes: `stagehand episodes delete 3 s01e01-04`.
  A file holding several episodes goes for all of them. `--dry-run` lists what would go.

## Searching

Searching finds releases and ranks them. `download` searches by itself when it needs to, so
running a search separately is mostly for seeing what's out there.

- See what's available for a series' wanted episodes: `stagehand search 3`
- See for particular episodes: `stagehand search 3 s02e05`
- See why each result scored as it did: `stagehand search 3 s02e05 --explain`
- Search and save the results for downloading: `stagehand search 3 s02e05 --save`

## Choosing a release

Saved results are the episode's candidates. Downloading takes them best first, and a
pinned candidate always comes first. Candidates are numbered as `candidates list` shows them.

- List an episode's candidates (`*` marks the next one to be taken): `stagehand candidates list 3 s02e05`
- Include unavailable and disqualified ones: `stagehand candidates list 3 s02e05 --all`
- Choose the third one: `stagehand candidates pin 3 s02e05 3`. Whatever became of it before,
  it's tried again. If the episode is already downloaded, the chosen one replaces its file
  once it has verified, and if a different one is downloading, that stops and the chosen one
  takes its place in the queue.
- Go back to choosing by score: `stagehand candidates unpin 3 s02e05`
- Never take the first one: `stagehand candidates exclude 3 s02e05 1 --reason "bad encode"`
- Give up on the one downloading, or next to download, and take the next best:
  `stagehand candidates skip 3 s02e05`

## Downloading

A download goes into a hidden `.stagehand-<id>.part` file beside its destination. It's checked
for resolution and audio language from the first 512 KiB, and moved into place under its final
name only once it's complete and verified. A file already at the destination that isn't one of
Stagehand's is never overwritten.

- Download an episode now, searching first if nothing is saved: `stagehand download 3 s02e05`
- Download several: `stagehand download 3 s02e05-08`
- See which release would be taken and where it would go, without downloading:
  `stagehand download 3 s02e05 --dry-run`
- Download a particular candidate, numbered as `candidates list` shows them: `stagehand download 3 s02e05 --candidate 2`
- Use only what's already saved: `stagehand download 3 s02e05 --no-search`
- Search again even though it was searched in the last `searchers.results_ttl` (4 hours by
  default), which a download otherwise skips: `stagehand download 3 s02e05 --force-search`
- Download without checking the file's contents: `stagehand download 3 s02e05 --no-verify`
- Pause: press Ctrl-C. Running the same command again resumes from the partial file.
- Try again after failures: `stagehand queue retry 3 s02e05`. This gives failed versions another
  go and downloads them now. Inside `run`, the queue picks them up. It searches again if that
  leaves nothing and the last search wasn't recent. Add `--force-search` to search regardless.

## The queue

The queue is every wanted episode that has a candidate to download, whether it's downloading
now or waiting its turn. Episodes you've moved come first, and the rest follow by air date,
oldest first. `stagehand run` keeps the first `retrievers.parallel` of them downloading, and
announces what arrived once the queue goes idle. An episode whose download fails waits for the
next check, or a `queue retry`, before it's tried again.

- See what's queued, with what each is downloading or would download: `stagehand queue list`
- Move an episode to the front: `stagehand queue move 3 s02e05 1`. If that puts it in a
  download slot, the download it displaces pauses and resumes later from where it stopped. A
  running `stagehand run` notices within a minute.
- See what finished in the last week: `stagehand queue history`, or `--days 30`
- Stop wanting an episode that's queued: `stagehand queue cancel 3 s02e05`. A replacement for
  a file you have is withdrawn, keeping the file.
- Download everything queued, without `run`: `stagehand queue run`
- Download just the next few: `stagehand queue run --limit 3`

## Naming

Files are named from the `naming` templates in the configuration. By default an episode
becomes `<Show>/s<season>/<Show>-s01e05.<Title>.mkv`, using only characters that never need
quoting in a shell. A multi-episode file is one file named for its range, such as
`Show-s01e01-e02.Pilot.mkv`.

- Preview an episode's path: `stagehand naming preview 3 s02e05`
- Preview a multi-episode file's name: `stagehand naming preview 3 s01e01-02 --together`

## Settings

The Settings page in the web interface edits most settings: the download defaults, the search
hours, credentials, notifiers, naming and the log level. Each field says where its value comes
from (the default, the config file, the environment, or set there), when a change applies, and
how to put back the file's value. Changes take effect without a restart. *Copy as YAML* turns
what you've set there into a fragment to paste into the config file.

**The web interface has no login.** Anyone who can reach the Settings page can change these
settings, passwords included, and everything else in the interface besides. If Stagehand is
reachable beyond your own machine, put it behind an authenticating proxy.

Settings stored in the database win over the configuration file. That's for tweaks you want to
keep without editing the file, and it's what the Settings page does.

- Show the resolved configuration: `stagehand config dump`
- Read one value: `stagehand config get retrievers.max_attempts`
- Store an override: `stagehand config set retrievers.parallel 2`
- Remove an override: `stagehand config unset retrievers.parallel`

## Looking inside a file

- Show a file's container, tracks, languages and dynamic range: `stagehand probe file.mkv`
- Check it the way a download is checked: `stagehand probe file.mkv --verify --resolutions HD --dynamic-range HDR,SDR --lang en,ja --original jpn`
- See only what a download would have when it's checked: `stagehand probe file.mkv --bytes 524288`
