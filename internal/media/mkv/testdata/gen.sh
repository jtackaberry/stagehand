#!/bin/sh
# Regenerates the Matroska fixtures. Needs ffmpeg, mkvmerge and python3. The video is a solid
# colour and the audio is silence, which keeps six-minute files to a few tens of KiB.
set -eu
cd "$(dirname "$0")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

video() { # name size seconds
	ffmpeg -loglevel error -y -f lavfi -i "color=c=blue:s=$2:r=1:d=$3" \
		-c:v libx264 -preset ultrafast -g 600 -an "$tmp/$1.mkv"
}
audio() { # name seconds
	ffmpeg -loglevel error -y -f lavfi -i anullsrc=r=8000:cl=mono -t "$2" \
		-c:a aac -b:a 8k "$tmp/$1.mka"
}
mux() { # out args...
	out=$1; shift
	# Exit status 1 is warnings only, such as reusing one audio file for two tracks.
	mkvmerge -q --no-date --disable-track-statistics-tags -o "$out" "$@" || [ $? -eq 1 ]
}

video hd 1920x1080 360
video sd 720x480 360
video thumb 160x120 360
video short 1920x1080 60
audio a 360
audio short 60

mux hd-eng-fre.mkv "$tmp/hd.mkv" --language 0:eng "$tmp/a.mka" --language 0:fre "$tmp/a.mka"
mux fra.mkv "$tmp/hd.mkv" --language 0:fre "$tmp/a.mka"
mux fra-und.mkv "$tmp/hd.mkv" --language 0:fre "$tmp/a.mka" --language 0:und "$tmp/a.mka"
mux pt-br.mkv "$tmp/hd.mkv" --language 0:pt-BR "$tmp/a.mka"
mux two-video.mkv "$tmp/thumb.mkv" "$tmp/hd.mkv" --language 0:eng "$tmp/a.mka"
mux no-audio.mkv "$tmp/hd.mkv"
mux short.mkv "$tmp/short.mkv" --language 0:eng "$tmp/short.mka"
mux sd-untagged.mkv "$tmp/sd.mkv" --language 0:und "$tmp/a.mka"

# Muxers write "und" explicitly these days, but older ones and some release tools leave the
# language out entirely. Blank out sd-untagged's language elements, and the video track's
# too, by overwriting each with a Void element of the same length.
python3 - sd-untagged.mkv <<'PY'
import sys
path = sys.argv[1]
data = bytearray(open(path, 'rb').read())
for elem in (b'\x22\xb5\x9c\x83und', b'\x22\xb5\x9d\x83und'):
    while (i := data.find(elem)) >= 0:
        data[i:i + 7] = b'\xec\x85' + bytes(5)
open(path, 'wb').write(data)
PY
