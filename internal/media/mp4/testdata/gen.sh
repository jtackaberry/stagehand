#!/bin/sh
# Regenerates the MP4 fixtures. Needs ffmpeg. The video is a solid colour and the audio is
# silence, which keeps six-minute files to a few tens of KiB.
set -eu
cd "$(dirname "$0")"

# The lavfi sources are endless, so every output is cut at six minutes. An input-side -t
# would only limit the input it precedes, and a missed one never ends.
video() { echo -f lavfi -i "color=c=blue:s=$1:r=1"; }
silence='-f lavfi -i anullsrc=r=8000:cl=mono'
enc='-t 360 -c:v libx264 -preset ultrafast -g 600 -c:a aac -b:a 8k'

# moov ahead of the media, as streaming-friendly files have it. Two audio tracks, one dubbed.
ffmpeg -loglevel error -y $(video 1920x1080) $silence $silence -map 0 -map 1 -map 2 $enc \
	-metadata:s:a:0 language=eng -metadata:s:a:1 language=fra -movflags +faststart faststart.mp4

# moov after the media, which is what a muxer writes unless asked otherwise.
ffmpeg -loglevel error -y $(video 1280x720) $silence $enc moov-at-end.mp4
