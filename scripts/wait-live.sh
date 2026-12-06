#!/bin/sh
# Waits until the app at $LIVE_URL is running a build at least as new as the newest of the
# source files given as arguments. A successful build alone doesn't prove that, because air
# builds its own binary and keeps the old app running when that build fails.
#
# Usage: wait-live.sh FILE...
# Environment: LIVE_URL (default http://localhost:8088), LIVE_TIMEOUT in seconds (default 45).
set -eu

url=${LIVE_URL:-http://localhost:8088}
timeout=${LIVE_TIMEOUT:-45}

if [ $# -eq 0 ]; then
    echo "wait-live: no source files given" >&2
    exit 2
fi

# Both sides are compared as epoch seconds: the build date is UTC ISO-8601 and mtimes are
# local, so comparing them as strings would go wrong by the UTC offset.
newest=$(stat -c %Y "$@" | sort -n | tail -n 1)

# Prints the running build's date, or nothing when the app is down (air restarts it after each
# build) or predates the build header.
build_date() {
    curl -fsS --max-time 2 -o /dev/null -D - "$url/healthz" 2>/dev/null |
        tr -d '\r' | sed -n 's/^[Xx]-[Ss]tagehand-[Bb]uild: *//p'
}

deadline=$(( $(date +%s) + timeout ))
build=
while :; do
    build=$(build_date || true)
    if [ -n "$build" ]; then
        built=$(date -d "$build" +%s 2>/dev/null || echo 0)
        if [ "$built" -ge "$newest" ]; then
            echo "live app is on build $build"
            exit 0
        fi
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
        break
    fi
    sleep 1
done

changed=$(date -u -d "@$newest" -Iseconds)
if [ -n "$build" ]; then
    echo "wait-live: the live app at $url is still on build $build, sources changed at $changed;" \
        "check air's output for a build error" >&2
else
    echo "wait-live: no build date from $url/healthz after ${timeout}s (sources changed at $changed);" \
        "the app is down or too old to report one, so check air's output" >&2
fi
exit 1
