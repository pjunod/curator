package probe_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/pjunod/monarr/internal/infra/probe"
)

func TestAV1FrameOnly(t *testing.T) {
	for profile, base := range map[int]string{0: "none", 1: "compatible"} {
		for _, plus := range []string{"", `,{"side_data_type":"HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}`} {
			raw := fmt.Sprintf(`{"streams":[{"codec_type":"video","codec_name":"av1","width":64,"height":64}],"frames":[{"media_type":"video","side_data_list":[{"side_data_type":"Dolby Vision Metadata","vdr_rpu_profile":%d,"bl_video_full_range_flag":1}%s]}]}`, profile, plus)
			i, err := probe.ParseFFprobe([]byte(raw), 1024)
			if err != nil {
				t.Fatal(err)
			}
			d := i.Video.DoVi
			if d == nil || d.Profile != 10 || d.RPUBase != base || d.BLCompatID != 0 || d.ELType != "none" || slices.Contains(i.Video.HDR, "hdr10plus") != (plus != "") {
				t.Errorf("%+v %v", d, i.Video.HDR)
			}
		}
	}
}
