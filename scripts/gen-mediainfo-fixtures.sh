#!/usr/bin/env bash
# Regenerates the mediainfo prober corpus (internal/domain/mediainfo/testdata).
#
# Fixtures are real container headers produced by ffmpeg and then truncated to
# a header window -- the first N KiB of an MKV or a faststart MP4 parses
# identically to the whole file for everything the prober reads (ADR 0013 §2).
# Intact-file and frame metadata tests use whole files.
# ffmpeg is a DEVELOPMENT tool only: monarr itself never shells out to it.
#
# Usage: scripts/gen-mediainfo-fixtures.sh [--av1-only]   (needs ffmpeg on PATH)
set -euo pipefail

out="$(cd "$(dirname "$0")/.." && pwd)/internal/domain/mediainfo/testdata"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$out"

# v <name> <size> <pixfmt> <vcodec> <extra video args...>
src() { ffmpeg -hide_banner -loglevel error -f lavfi -i "testsrc2=size=$1:rate=24:duration=1" -f lavfi -i "sine=frequency=440:duration=1"; }

gen() { # gen <outfile> <ffmpeg args...>
  local f="$1"; shift
  ffmpeg -hide_banner -loglevel error -y \
    -f lavfi -i "testsrc2=size=${SIZE}:rate=24:duration=${DUR:-1}" \
    -f lavfi -i "sine=frequency=440:sample_rate=48000:duration=${DUR:-1}" \
    "$@" "$tmp/$f"
}

trunc() { # trunc <src> <destname> <kib>
  head -c "$(( $3 * 1024 ))" "$tmp/$1" > "$out/$2"
  printf '%s original-size=%s\n' "$2" "$(stat -c%s "$tmp/$1")" >> "$out/SIZES.txt"
}
copy() { cp "$tmp/$1" "$out/$2"; }

# FFmpeg 9.1 can transcode Dolby Vision from the HEVC fixtures below.
# Save the first frame whole. libdav1d exposes its side data to ffprobe.
# Skip unsupported encoders without overwriting the committed fixtures.
av1_fixtures() (
  cd "$out/../../../.."
  capture() {
    local file="$1"
    ffprobe -v quiet -print_format json -show_streams -show_format -show_frames \
      -read_intervals '%+#1' "internal/domain/mediainfo/testdata/$file" \
      > "internal/infra/probe/testdata/$file.ffprobe.json"
  }
  if ffmpeg -hide_banner -h encoder=libsvtav1 2>&1 | grep -F -- '-dolbyvision' >/dev/null; then
    dv() {
      local src="$1" dst="$2"; shift 2
      ffmpeg -hide_banner -loglevel error -y -i "$out/$src" -frames:v 1 \
        -c:v libsvtav1 -preset 12 -pix_fmt yuv420p10le -dolbyvision 1 "$@" \
        -strict unofficial "$tmp/$dst"
    }
    p81=mp4-64p-hevc-dv-p81.mp4
    dv "$p81" mp4-64p-av1-dv-p101.mp4 -tag:v dav1
    dv "$p81" mkv-64p-av1-dv-p101.mkv
    dv "$p81" mkv-64p-av1-dv-p104.mkv -vf setparams=color_trc=arib-std-b67
    # The scaler rejects IPT-C2, so tag the input BT.2020 for the resize.
    # FFmpeg then writes a 10.1 configuration despite the full-range P5
    # RPU. Restore the compatibility ID in byte 4 of dvvC, leaving the RPU.
    dv mp4-2160p-hevc-dv-p5.mp4 mp4-64p-av1-dv-p100.mp4 -tag:v dav1 \
      -vf setparams=colorspace=bt2020nc,scale=64:64
    python3 - "$tmp/mp4-64p-av1-dv-p100.mp4" <<'PY'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
data = bytearray(p.read_bytes())
pos = data.index(b'dvvC') + 4 + 4
assert data[pos] >> 4 in (0, 1)
data[pos] &= 0x0f
p.write_bytes(data)
PY
    for file in "$tmp"/*-64p-av1-dv-*; do
      cp "$file" "$out/"
      capture "${file##*/}"
    done
  fi

  # libaom passes through ST 2094-40 metadata where SVT drops it.
  if ffmpeg -hide_banner -encoders | grep -F libaom-av1 >/dev/null; then
    file=mkv-64p-av1-hdr10plus.mkv
    ffmpeg -hide_banner -loglevel error -y -i "$out/mp4-64p-hevc-hdr10plus.mp4" \
      -frames:v 1 -c:v libaom-av1 -cpu-used 8 -pix_fmt yuv420p10le -strict unofficial "$tmp/$file"
    if ffprobe -v quiet -show_frames "$tmp/$file" | grep -F SMPTE2094-40 >/dev/null; then
      copy "$file" "$file"
      capture "$file"
    fi
  fi
)

if [[ "${1:-}" == --av1-only ]]; then
  av1_fixtures
  exit
fi

: > "$out/SIZES.txt"

SIZE=1920x1080 gen a.mkv -c:v libx264 -preset ultrafast -pix_fmt yuv420p -c:a ac3 -ac 6 -f matroska
trunc a.mkv mkv-1080p-h264-ac3.mkv 64

SIZE=3840x2160 gen b.mkv -c:v libx265 -preset ultrafast -pix_fmt yuv420p10le \
  -color_primaries bt2020 -color_trc smpte2084 -colorspace bt2020nc \
  -strict -2 -c:a truehd -ac 6 -f matroska
trunc b.mkv mkv-2160p-hevc-hdr10-truehd.mkv 64

SIZE=1920x1080 gen c.mkv -c:v libx265 -preset ultrafast -pix_fmt yuv420p10le \
  -color_primaries bt2020 -color_trc arib-std-b67 -colorspace bt2020nc \
  -c:a eac3 -ac 6 -f matroska
trunc c.mkv mkv-1080p-hevc-hlg-eac3.mkv 64

SIZE=1920x800 gen d.mkv -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
  -strict -2 -c:a dca -ac 6 -f matroska
trunc d.mkv mkv-1080p-scope-h264-dts.mkv 64

SIZE=720x576 gen e.mkv -c:v mpeg2video -flags +ilme+ildct -top 1 -pix_fmt yuv420p \
  -c:a ac3 -ac 2 -f matroska
trunc e.mkv mkv-576i-mpeg2-ac3.mkv 64

SIZE=1280x720 gen f.mkv -c:v libx264 -preset ultrafast -pix_fmt yuv420p -c:a aac -ac 2 -f matroska
trunc f.mkv mkv-720p-h264-aac.mkv 64

# The two fixtures that are WHOLE rather than header windows.
#
# Every other MKV here is the first 64 KiB of a real file, which parses
# identically for everything the prober reads -- and, since monarr learned to
# compare a Matroska Segment's declared length against the bytes on disk, is
# also correctly reported as TRUNCATED. That is a true statement about those
# fixtures and useful coverage in its own right, but it leaves nothing to
# stand in for an ordinary intact file. crf 51 keeps a whole one in the same
# size class as the windows. Two of them, at the resolutions the app-level
# probe tests assert.
SIZE=1280x720 gen fw.mkv -c:v libx264 -preset ultrafast -crf 51 -pix_fmt yuv420p -c:a aac -ac 2 -f matroska
copy fw.mkv mkv-720p-h264-aac-whole.mkv
SIZE=1920x1080 gen aw.mkv -c:v libx264 -preset ultrafast -crf 51 -pix_fmt yuv420p -c:a ac3 -ac 6 -f matroska
copy aw.mkv mkv-1080p-h264-ac3-whole.mkv

# A whole file whose audio track DECLARES its language (ADR 0022): the
# German dub of an English film, the case that made language a criterion.
# Every other fixture is untagged, which the prober reads as "undeclared".
SIZE=1920x1080 gen gw.mkv -c:v libx264 -preset ultrafast -crf 51 -pix_fmt yuv420p -c:a ac3 -ac 6 \
  -metadata:s:a:0 language=ger -f matroska
copy gw.mkv mkv-1080p-h264-ac3-ger-whole.mkv

SIZE=1920x1080 gen g.mkv -c:v libx264 -preset ultrafast -pix_fmt yuv420p -c:a flac -ac 6 -f matroska
trunc g.mkv mkv-1080p-h264-flac.mkv 64

SIZE=1920x1080 DUR=0.5 gen h.mkv -c:v libaom-av1 -cpu-used 8 -pix_fmt yuv420p -c:a libopus -ac 2 -strict -2 -f matroska
trunc h.mkv mkv-1080p-av1-opus.mkv 64

SIZE=1920x1080 gen i.mp4 -c:v libx264 -preset ultrafast -pix_fmt yuv420p -c:a aac -ac 2 -movflags +faststart -f mp4
trunc i.mp4 mp4-1080p-h264-aac-faststart.mp4 64

SIZE=1920x1080 DUR=0.05 gen j.mp4 -c:v libx264 -preset ultrafast -crf 51 -pix_fmt yuv420p -c:a aac -ac 2 -f mp4
copy j.mp4 mp4-1080p-h264-aac-moov-at-end.mp4

SIZE=3840x2160 gen k.mp4 -c:v libx265 -preset ultrafast -pix_fmt yuv420p10le -tag:v hvc1 \
  -color_primaries bt2020 -color_trc smpte2084 -colorspace bt2020nc \
  -c:a eac3 -ac 6 -movflags +faststart -f mp4
trunc k.mp4 mp4-2160p-hevc-hdr10-eac3.mp4 64

SIZE=854x480 gen l.mp4 -c:v libx264 -preset ultrafast -pix_fmt yuv420p -c:a ac3 -ac 2 -movflags +faststart -f mp4
trunc l.mp4 mp4-480p-h264-ac3.mp4 64

# An AVI: a container the native prober deliberately does not deep-parse.
SIZE=1280x720 gen m.avi -c:v mpeg4 -pix_fmt yuv420p -c:a ac3 -ac 2 -f avi
trunc m.avi avi-720p-mpeg4-ac3.avi 32

# HDR10+ (ADR 0031): x265 writes SMPTE ST 2094-40 SEI from a dynamic-metadata
# JSON. HDR10+ lives in the frames, not the headers, so these stay whole
# (a few KiB): the probe reads the first access unit.
cat > "$tmp/hdr10plus.json" <<'JSON'
{"JSONInfo":{"HDR10plusProfile":"A","Version":"1.0"},"SceneInfo":[{"BezierCurveData":{"Anchors":[256,256,256,256,256,256,256,256,256],"KneePointX":0,"KneePointY":0},"LuminanceParameters":{"AverageRGB":100,"LuminanceDistributions":{"DistributionIndex":[1,5,10,25,50,75,90,95,99],"DistributionValues":[0,0,0,0,0,0,0,0,0]},"MaxScl":[1000,1000,1000]},"NumberOfWindows":1,"TargetedSystemDisplayMaximumLuminance":400,"SceneFrameIndex":0,"SceneId":0,"SequenceFrameIndex":0}],"SceneInfoSummary":{"SceneFirstFrameIndex":[0],"SceneFrameNumbers":[1]},"ToolInfo":{"Tool":"monarr-fixtures","Version":"1"}}
JSON
ffmpeg -hide_banner -loglevel error -y -f lavfi -i "testsrc2=size=64x64:rate=25:duration=0.04" \
  -pix_fmt yuv420p10le -c:v libx265 -tag:v hvc1 \
  -x265-params "log-level=error:hdr10=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:dhdr10-info=$tmp/hdr10plus.json" \
  "$tmp/n.mp4"
ffmpeg -hide_banner -loglevel error -y -i "$tmp/n.mp4" -c copy "$tmp/n.mkv"
copy n.mp4 mp4-64p-hevc-hdr10plus.mp4
copy n.mkv mkv-64p-hevc-hdr10plus.mkv

# The original HEVC Dolby Vision fixtures are kept whole, copied from plurx,
# where they were authored with libdovi (dovi_tool) and checked with ffprobe:
#   mkv-64p-hevc-dv-p7-fel.mkv  tools/dv_quality/backends/combined/source.mkv
#   mp4-2160p-hevc-dv-p5.mp4    crates/plurxd/fixtures/linux-dolby/p5_4k24_fresh.mp4
#   mp4-64p-hevc-dv-p81.mp4     crates/plurx-core/tests/fixtures/dv-runtime/authored.mp4 (fragmented)
# The RPU-only fixtures in mediainfo/dovi/testdata come from
#   tools/dv_quality/backends/parsed-rpu/fixtures.

av1_fixtures
ls -la "$out"
