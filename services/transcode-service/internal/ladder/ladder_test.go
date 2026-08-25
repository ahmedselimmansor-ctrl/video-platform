package ladder

import (
	"testing"
)

func TestSelectSkipsUpscaling(t *testing.T) {
	// A 480p source should never produce a 1080p rendition: upscaling costs
	// encoding time and bandwidth for a stream that is strictly worse.
	selected, err := Select(Source{Width: 854, Height: 480, FrameRate: 30, DurationMS: 60000})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	for _, r := range selected {
		if r.Height > 480 {
			t.Errorf("rendition %s exceeds the 480p source", r.Name)
		}
	}
	if got := Names(selected); len(got) != 4 {
		t.Errorf("expected 144p-480p, got %v", got)
	}
}

func TestSelectIncludesFullLadderForUHDSource(t *testing.T) {
	selected, err := Select(Source{Width: 3840, Height: 2160, FrameRate: 30, DurationMS: 60000})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selected) != len(rungs) {
		t.Fatalf("expected the full ladder, got %d rungs", len(selected))
	}
}

// Even a postage-stamp source has to produce something playable.
func TestSelectAlwaysReturnsAtLeastOneRung(t *testing.T) {
	selected, err := Select(Source{Width: 128, Height: 72, FrameRate: 24, DurationMS: 5000})
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selected) != 1 || selected[0].Name != "144p" {
		t.Fatalf("expected a single 144p rung, got %v", Names(selected))
	}
}

func TestSelectRejectsInvalidSource(t *testing.T) {
	if _, err := Select(Source{Width: 0, Height: 0}); err == nil {
		t.Fatal("a source with no dimensions must be rejected")
	}
}

func TestFrameRateIsCappedAtSource(t *testing.T) {
	// 24 fps input must not be encoded at 30 fps — that just duplicates frames.
	selected, _ := Select(Source{Width: 1920, Height: 1080, FrameRate: 24, DurationMS: 60000})
	for _, r := range selected {
		if r.FrameRate > 24 {
			t.Errorf("%s: frame rate %d exceeds the 24 fps source", r.Name, r.FrameRate)
		}
	}
}

func TestHighFrameRatePreservedOnlyWhereVisible(t *testing.T) {
	selected, _ := Select(Source{Width: 1920, Height: 1080, FrameRate: 60, DurationMS: 60000})

	for _, r := range selected {
		switch {
		case r.Height >= 720 && r.FrameRate != 60:
			t.Errorf("%s should keep 60 fps, got %d", r.Name, r.FrameRate)
		case r.Height < 720 && r.FrameRate != 30:
			t.Errorf("%s should stay at 30 fps, got %d", r.Name, r.FrameRate)
		}
	}
}

func TestHighFrameRateRaisesBitrate(t *testing.T) {
	at30, _ := Select(Source{Width: 1920, Height: 1080, FrameRate: 30, DurationMS: 1000})
	at60, _ := Select(Source{Width: 1920, Height: 1080, FrameRate: 60, DurationMS: 1000})

	find := func(rs []Rung, name string) Rung {
		for _, r := range rs {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("rendition %s not found", name)
		return Rung{}
	}
	// Doubling the frame rate without raising the bitrate halves the quality.
	if find(at60, "1080p").VideoBitrate <= find(at30, "1080p").VideoBitrate {
		t.Error("60 fps should be allocated more bits than 30 fps at the same resolution")
	}
}

// These invariants are the ones that produce broken playback rather than a
// build failure, so they are asserted explicitly.
func TestFullLadderSatisfiesInvariants(t *testing.T) {
	if err := Validate(All()); err != nil {
		t.Fatalf("the shipped ladder is invalid: %v", err)
	}
}

func TestValidateRejectsEmptyLadder(t *testing.T) {
	if err := Validate(nil); err == nil {
		t.Fatal("an empty ladder must be rejected")
	}
}

func TestValidateRejectsGOPThatBreaksSegmentAlignment(t *testing.T) {
	bad := []Rung{{Name: "720p", Width: 1280, Height: 720, VideoBitrate: 2_500_000, GOPSeconds: 3}}
	// 3 does not divide 4, so segments cannot start on a keyframe.
	if err := Validate(bad); err == nil {
		t.Fatal("a GOP that does not divide the segment duration must be rejected")
	}
}

func TestValidateRejectsNonMonotonicBitrates(t *testing.T) {
	bad := []Rung{
		{Name: "480p", Width: 854, Height: 480, VideoBitrate: 3_000_000, GOPSeconds: 4},
		{Name: "720p", Width: 1280, Height: 720, VideoBitrate: 2_500_000, GOPSeconds: 4},
	}
	// A higher rung that costs more bits but looks worse is the one bug ABR
	// logic cannot recover from on its own.
	if err := Validate(bad); err == nil {
		t.Fatal("a higher resolution with a lower bitrate must be rejected")
	}
}

func TestValidateRejectsOddDimensions(t *testing.T) {
	bad := []Rung{{Name: "odd", Width: 641, Height: 361, VideoBitrate: 700_000, GOPSeconds: 4}}
	if err := Validate(bad); err == nil {
		t.Fatal("odd dimensions break 4:2:0 chroma subsampling and must be rejected")
	}
}

func TestValidateRejectsDuplicateRenditions(t *testing.T) {
	bad := []Rung{
		{Name: "720p", Width: 1280, Height: 720, VideoBitrate: 2_500_000, GOPSeconds: 4},
		{Name: "720p", Width: 1280, Height: 720, VideoBitrate: 2_600_000, GOPSeconds: 4},
	}
	if err := Validate(bad); err == nil {
		t.Fatal("duplicate rendition names must be rejected")
	}
}

func TestSelectedLaddersAlwaysValidate(t *testing.T) {
	for _, src := range []Source{
		{Width: 256, Height: 144, FrameRate: 30},
		{Width: 640, Height: 360, FrameRate: 24},
		{Width: 1920, Height: 1080, FrameRate: 60},
		{Width: 3840, Height: 2160, FrameRate: 60},
		{Width: 1080, Height: 1920, FrameRate: 30}, // vertical video
	} {
		selected, err := Select(src)
		if err != nil {
			t.Fatalf("%dx%d: select: %v", src.Width, src.Height, err)
		}
		if err := Validate(selected); err != nil {
			t.Errorf("%dx%d produced an invalid ladder: %v", src.Width, src.Height, err)
		}
	}
}

func TestEstimatedOutputMinutes(t *testing.T) {
	selected, _ := Select(Source{Width: 1280, Height: 720, FrameRate: 30, DurationMS: 600_000})
	// 5 rungs (144p-720p) x 10 minutes.
	if got := EstimatedOutputMinutes(selected, 600_000); got != 50 {
		t.Fatalf("got %v output minutes, want 50", got)
	}
}
