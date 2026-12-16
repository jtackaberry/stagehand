#!/bin/bash
# Regenerates the dynamic range fixtures: three 64x64 frames of HEVC in each format, in
# Matroska here and in MP4 (moov in front, and at the end) in ../../mp4/testdata.
#
# Made with ffmpeg 7.0 (static build, libx265 3.5+), mkvmerge 82.0, dovi_tool 2.3.4 and
# mediainfo 24.01. dovi_tool isn't on crates.io; the release binaries are at
# https://github.com/quietvoid/dovi_tool/releases.
#
# Dolby Vision: libx265 ignores dolby-vision-rpu when driven through ffmpeg (only the x265
# CLI reads it), so the RPUs are added afterwards with dovi_tool inject-rpu. The profile 8.1
# RPUs come from dovi_tool generate. It can't generate profile 5, so those are dovi_tool's
# own profile 5 test RPU, one per frame. Every fixture is checked against mediainfo below,
# and the script stops if one doesn't read as it should.
set -euo pipefail
cd "$(dirname "$0")"
mp4dir=../../mp4/testdata
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cat > "$tmp/hdr10plus.json" <<'EOF'
{"SceneInfo":[{"BezierCurveData":{"Anchors":[256,512,768,1024,1280,1536,1792,2048,2304],
"KneePointX":0,"KneePointY":0},"LuminanceParameters":{"AverageRGB":1000,
"LuminanceDistributions":{"DistributionIndex":[1,5,10,25,50,75,90,95,99],
"DistributionValues":[0,0,0,0,0,0,0,0,0]},"MaxScl":[1000,1000,1000]},"NumberOfWindows":1,
"TargetedSystemDisplayMaximumLuminance":400,"SceneFrameIndex":0,"SceneId":0,
"SequenceFrameIndex":0}],"SceneInfoSummary":{"SceneFirstFrameIndex":[0],
"SceneFrameNumbers":[3]},"ToolInfo":{"Tool":"hand","Version":"1"}}
EOF
cat > "$tmp/p81.json" <<'EOF'
{"cm_version":"V29","profile":"8.1","length":3,"level6":{"max_display_mastering_luminance":1000,
"min_display_mastering_luminance":1,"max_content_light_level":1000,
"max_frame_average_light_level":400}}
EOF
dovi_tool generate -j "$tmp/p81.json" -o "$tmp/rpu81.bin" >/dev/null
curl -fsSL -o "$tmp/p5.bin" https://raw.githubusercontent.com/quietvoid/dovi_tool/2.3.4/assets/tests/profile5.bin
cat "$tmp/p5.bin" "$tmp/p5.bin" "$tmp/p5.bin" > "$tmp/rpu5.bin"

md='master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400'
pq="colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:hdr10=1:$md"
vbv='vbv-bufsize=1000:vbv-maxrate=1000' # x265 insists on these for Dolby Vision

hevc() { # name x265-params ffmpeg-args...
	name=$1 params=$2
	shift 2
	ffmpeg -loglevel error -y -f lavfi -i color=c=blue:s=64x64:r=1:d=3 -pix_fmt yuv420p10le \
		-c:v libx265 -x265-params "log-level=error:keyint=3:$params" "$@" "$tmp/$name.hevc"
}
mkv() { # name mkvmerge-track-options...
	name=$1
	shift
	mkvmerge -q --no-date --disable-track-statistics-tags -o "$name.mkv" "$@" "$tmp/$name.hevc"
}

hevc sdr "colorprim=bt709:transfer=bt709:colormatrix=bt709"
# HLG as broadcasters write it: the VUI says BT.2020 (14) for SDR players, and only the
# alternative transfer SEI says HLG (18).
hevc hlg "colorprim=bt2020:transfer=bt2020-10:colormatrix=bt2020nc:atc-sei=18"
hevc hdr10 "$pq"
hevc hdr10plus "$pq:dhdr10-info=$tmp/hdr10plus.json"
hevc dv5-bare "dolby-vision-profile=5:$vbv"
hevc dv81-bare "dolby-vision-profile=8.1:$vbv:$pq"
dovi_tool inject-rpu -i "$tmp/dv5-bare.hevc" --rpu-in "$tmp/rpu5.bin" -o "$tmp/dv5.hevc" >/dev/null
dovi_tool inject-rpu -i "$tmp/dv81-bare.hevc" --rpu-in "$tmp/rpu81.bin" -o "$tmp/dv81.hevc" >/dev/null

# mkvmerge writes the Dolby Vision record from the RPUs, but no container colour unless told,
# which is how most web releases arrive. HLG's container says BT.2020 with the SDR-compatible
# transfer (14), the case where reading the container alone gets it wrong, and HDR10's says PQ.
for f in sdr hdr10plus dv5 dv81; do mkv $f; done
mkv hlg --colour-primaries 0:9 --colour-transfer-characteristics 0:14
mkv hdr10 --colour-primaries 0:9 --colour-transfer-characteristics 0:16

# Dolby Vision RPUs without a configuration record, as older muxers left them: dv81.mkv with
# its BlockAdditionMapping overwritten by a Void element of the same length.
python3 - <<'PY'
data = bytearray(open('dv81.mkv', 'rb').read())
i = data.find(b'\x41\xe4')  # BlockAdditionMapping
assert i > 0 and data[i + 2] & 0x80, 'expected a one-byte size'
total = 3 + (data[i + 2] & 0x7F)
data[i:i + total] = b'\xec\x01' + (total - 9).to_bytes(7, 'big') + bytes(total - 9)
open('dv81-norecord.mkv', 'wb').write(data)
PY

# MP4 by copying the stream. Profile 5 takes the dvh1 sample entry, since it has no HEVC
# fallback; the others stay hvc1.
for f in sdr hlg hdr10 hdr10plus dv5 dv81; do
	tag=hvc1
	[ $f = dv5 ] && tag=dvh1
	ffmpeg -loglevel error -y -i $f.mkv -c copy -tag:v $tag -strict unofficial -movflags +faststart "$mp4dir/$f-front.mp4"
	ffmpeg -loglevel error -y -i $f.mkv -c copy -tag:v $tag -strict unofficial "$mp4dir/$f-end.mp4"
done

# What mediainfo said when these were made: HDR format, its compatibility, and the transfer
# (with the original transfer, which is where it reports the alternative transfer SEI).
check() { # file expected
	got=$(mediainfo --Inform="Video;%HDR_Format%|%HDR_Format_Compatibility%|%transfer_characteristics%|%transfer_characteristics_Original%" "$1")
	if [ -n "${SHOW:-}" ]; then
		echo "$1: $got"
	elif [ "$got" != "$2" ]; then
		echo "$1: mediainfo says '$got', expected '$2'" >&2
		exit 1
	fi
}
for f in sdr.mkv $mp4dir/sdr-front.mp4 $mp4dir/sdr-end.mp4; do check $f '||BT.709|'; done
for f in hlg.mkv $mp4dir/hlg-front.mp4 $mp4dir/hlg-end.mp4; do check $f '||BT.2020 (10-bit)|HLG / BT.2020 (10-bit)'; done
for f in hdr10.mkv $mp4dir/hdr10-front.mp4 $mp4dir/hdr10-end.mp4; do check $f 'SMPTE ST 2086|HDR10|PQ|'; done
for f in hdr10plus.mkv $mp4dir/hdr10plus-front.mp4 $mp4dir/hdr10plus-end.mp4; do
	check $f 'SMPTE ST 2094 App 4|HDR10+ Profile B|PQ|'
done
for f in dv5.mkv $mp4dir/dv5-front.mp4 $mp4dir/dv5-end.mp4; do check $f 'Dolby Vision|||'; done
for f in dv81.mkv $mp4dir/dv81-front.mp4 $mp4dir/dv81-end.mp4; do
	check $f 'Dolby Vision / SMPTE ST 2086|HDR10 / HDR10|PQ|'
done
# Without the record mediainfo doesn't see Dolby Vision at all, which is the point of it.
check dv81-norecord.mkv 'SMPTE ST 2086|HDR10|PQ|'
