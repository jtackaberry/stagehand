# Stagehand

Stagehand is a manager for your favourite TV series, geared toward self-hosters and
homelabbers. It automatically downloads new episodes of the TV shows in your library from
Easynews, and provides a convenient web interface to download previously aired episodes.

Some of the highlights:

* Supports episode metadata from multiple providers (TheTVDB and TVmaze), allowing you to
  pick the preferred provider per series in case their episode numbering disagrees
* Per-series configuration for preferred episode quality (resolution/dynamic range) and
  language.  Stagehand downloads the optimal file based on your preferences
* Customizable filename templates to fit with your existing naming conventions
* You can cherry-pick your own downloads per episode, in case you want a different
  version than what Stagehand thinks is ideal
* Automatically notifies other services like Kodi and Jellyfin to rescan their libraries
  when new content is available
* Modern web interface that works well on mobile

Currently only [Easynews](https://www.easynews.com/) is supported as a provider.  Generic
NNTP (with NZB) isn't currently supported.

![](https://stagehand.ca/img/screenshot1.jpg)

(This version of Stagehand is a Go-based rewrite of my original Python version, using a
more modern web stack and adding significant new features. The Python version is still
available in the [now-defunct master branch](https://github.com/jtackaberry/stagehand/tree/master).)


## Getting started

Binary releases are available for download, but the easiest way to run Stagehand is using
an OCI container.  This assumes your TV directory is `/nas/tv` and you want to run
Stagehand as the current user:

```sh
# Create a path on the host owned by yourself for Stagehand's database
mkdir -p $HOME/.local/share/stagehand

# Run the container as the current user, with /nas/tv as the media directory
docker run -t --name stagehand -u $UID:$UID -p 8088:8088 \
  -v $HOME/.local/share/stagehand:/data -v /nas/tv:/tv \
  ghcr.io/jtackaberry/stagehand:beta
```

You can now browse to http://localhost:8088 (or the Docker host's LAN IP) and head to the
Settings page.  Minimally you will need to configure your Easynews credentials in the
*Searching* section.

👉 You can daemonize the container by replacing `-t` in the command line above with `-d`.

**The web interface has no login.** Anyone who can reach the Settings page can change
Stagehand's settings, including passwords. It's left as an exercise for the user to put
Stagehand behind an authenticating reverse proxy.

## Screenshots

![](https://stagehand.ca/img/screenshot2.jpg)
![](https://stagehand.ca/img/screenshot3.jpg)

## Configuration

Most users will be fine with using the Settings page in the web console.

Configuration values can be specified in a number of ways, in order of highest precedence
to lowest:

1. Command line flags, e.g. `--set misc.loglevel=debug` or aliases (`-v`)
2. The Settings page in the web console, which stores values in the database
3. Environment variables (e.g. `STAGEHAND_MISC_LOGLEVEL`)
4. YAML config files whose paths are specified by the `-c` flag, e.g. `stagehand run -c /tmp/stagehand.yaml`
5. Hardcoded defaults

Without passing the `-c` flag, Stagehand will look in `~/.config/stagehand/*.yaml` for
config files.  If a glob is given as the `-c` argument, the glob is resolved on startup,
and the matching files are deep-merged in lexical order.  You can also pass multiple `-c`
flags, for example `stagehand run -c '/config/*.yaml' -c '/secrets/*.yaml'`.

If you want to disable web-based configuration and use file-based configuration
exclusively, you can set the environment variable `STAGEHAND_WEB_SETTINGS_ENABLED` to
`false` (e.g. by passing `-e STAGEHAND_WEB_SETTINGS_ENABLED=false` to docker).

See [example.yaml](./example.yaml) for a fully commented version of all of Stagehand's
settings and their defaults. At minimum you'll want:

```yaml
searchers:
  easynews:
    username: ...
    password: ...

# If you're not using the docker container, specify your media directory here. (With the
# container, you bind-mount the media directory at /tv instead.)
misc:
  tvdir: /nas/tv
```

## AI Disclosure

Stagehand was [originally written in
Python](https://github.com/jtackaberry/stagehand/tree/master) back in 2012, with a bit of
a modernization effort in 2017. The sticky parts around episode metadata reconciliation
were slogged out the old fashioned way.

The Go version of Stagehand however was mostly written using LLMs (Opus 5.5 in particular,
with a bit of Sonnet 5.5 for cosmetic work).  I chose the tech stack based on my own
personal development preferences (Go, shadcn-templ, HTMX 4.0 with SSE, Tailwind), started
from my standard Go project template, went through a substantial AI-assisted design round
using the original Python as reference, then had AI write the majority of new code over
the course of a couple months.
