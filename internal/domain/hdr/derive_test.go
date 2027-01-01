package hdr

import (
	"reflect"
	"testing"
)

func TestDerive(t *testing.T) {
	cases := []struct {
		name   string
		caps   DeviceCaps
		order  []Tier
		ties   [][]Tier
		reject []Tier
	}{
		{
			// Decodes everything: the full order, single-layer DV tied, nothing refused.
			name:  "full FEL player",
			caps:  DeviceCaps{DolbyVision: true, FEL: true, Profile10: true, Profile5: true, HDR10Plus: true, HDR10: true, HLG: true},
			order: []Tier{TierDVP7FEL, TierDVP7MEL, TierDVP8, TierDVP10, TierDVP5, TierDVP10NoBase, TierHDR10Plus, TierHDR10, TierHLG},
			ties:  [][]Tier{{TierDVP7MEL, TierDVP8, TierDVP10, TierDVP5, TierDVP10NoBase}},
		},
		{
			// Drops the EL: FEL, MEL and 8.1 are one picture; HDR10+ falls
			// back to its static base.
			name:   "DV TV without FEL or HDR10+",
			caps:   DeviceCaps{DolbyVision: true, Profile5: true, HDR10: true, HLG: true},
			order:  []Tier{TierDVP7FEL, TierDVP7MEL, TierDVP8, TierDVP5, TierDVP10, TierHDR10Plus, TierHDR10, TierHLG},
			ties:   [][]Tier{{TierDVP7FEL, TierDVP7MEL, TierDVP8, TierDVP5}, {TierDVP10, TierHDR10Plus, TierHDR10}},
			reject: []Tier{TierDVP10NoBase},
		},
		{
			// A browser with HDR10 only: every Dolby Vision tier with a base
			// plays that base, and profile 5, which has none, is refused. HLG
			// it shows as SDR, so the two are one picture.
			name:   "HDR10 browser",
			caps:   DeviceCaps{HDR10: true},
			order:  []Tier{TierDVP7FEL, TierDVP7MEL, TierDVP8, TierDVP10, TierHDR10Plus, TierHDR10, TierHLG, TierSDR},
			ties:   [][]Tier{{TierDVP7FEL, TierDVP7MEL, TierDVP8, TierDVP10, TierHDR10Plus, TierHDR10}, {TierHLG, TierSDR}},
			reject: []Tier{TierDVP5, TierDVP10NoBase},
		},
	}
	for _, tc := range cases {
		order, ties, reject := Derive(tc.caps)
		if !reflect.DeepEqual(order, tc.order) || !reflect.DeepEqual(ties, tc.ties) || !reflect.DeepEqual(reject, tc.reject) {
			t.Errorf("%s:\n order  %v\n ties   %v\n reject %v\nwant\n order  %v\n ties   %v\n reject %v",
				tc.name, order, ties, reject, tc.order, tc.ties, tc.reject)
		}
	}
}

// An SDR-only screen tone-maps every HDR tier to the same picture: one tie
// with SDR itself, so nothing is worth an upgrade there (not even leaving an
// SDR file), and profile 5 (no base layer) refused.
func TestDeriveForAnSDRScreen(t *testing.T) {
	order, ties, reject := Derive(DeviceCaps{})
	if len(order) == 0 || len(ties) != 1 || len(ties[0]) != len(order) {
		t.Fatalf("order %v ties %v: every tier should tie on an SDR screen", order, ties)
	}
	if order[len(order)-1] != TierSDR {
		t.Errorf("order %v: SDR should tie with the tiers the screen shows as SDR", order)
	}
	if !reflect.DeepEqual(reject, []Tier{TierDVP5, TierDVP10NoBase}) {
		t.Errorf("reject = %v", reject)
	}
}
