// Package ladder defines the adaptive-bitrate encoding ladder.
//
// This is the single place that decides encoding parameters. Changing a bitrate
// or adding a rendition here changes what every future job produces, so the
// ladder is versioned: LadderVersion is stored on each video, which lets a
// future change re-encode the catalogue selectively rather than all at once.
package ladder

import (
	"fmt"
	"sort"
)

// Version is bumped whenever the rungs below change in a way that makes
// existing output non-equivalent. Segments live at
// gs://.../{video_id}/hls/{rendition}/, so a bump also invalidates the CDN
// cache for re-encoded videos — which is why it is not bumped casually.
const Version int64 = 1

// Codec identifies the video codec for a rung.
type Codec string

const (
	CodecH264 Codec = "h264"
	CodecVP9  Codec = "vp9"
	CodecHEVC Codec = "hevc"
)

// Rung is one rendition in the ladder.
type Rung struct {
	Name         string
	Width        int
	Height       int
	VideoBitrate int // bits per second
	AudioBitrate int
	FrameRate    int
	Codec        Codec
	Profile      string
	// GOPSeconds must divide evenly into SegmentSeconds, or segments cannot
	// start on a keyframe and every rendition switch causes a visible glitch.
	GOPSeconds int
}

// SegmentSeconds is the VOD segment duration.
//
// Shorter segments start faster and adapt more responsively but multiply the
// request count and the manifest size. Four seconds is where the CDN request
// rate stays sane and adaptation is still quick enough not to be noticed.
const SegmentSeconds = 4

// Rungs, lowest first. Ordering matters: Select relies on it.
var rungs = []Rung{
	{Name: "144p", Width: 256, Height: 144, VideoBitrate: 120_000, AudioBitrate: 64_000, FrameRate: 30, Codec: CodecH264, Profile: "baseline", GOPSeconds: 2},
	{Name: "240p", Width: 426, Height: 240, VideoBitrate: 300_000, AudioBitrate: 64_000, FrameRate: 30, Codec: CodecH264, Profile: "baseline", GOPSeconds: 2},
	{Name: "360p", Width: 640, Height: 360, VideoBitrate: 700_000, AudioBitrate: 128_000, FrameRate: 30, Codec: CodecH264, Profile: "main", GOPSeconds: 4},
	{Name: "480p", Width: 854, Height: 480, VideoBitrate: 1_200_000, AudioBitrate: 128_000, FrameRate: 30, Codec: CodecH264, Profile: "main", GOPSeconds: 4},
	{Name: "720p", Width: 1280, Height: 720, VideoBitrate: 2_500_000, AudioBitrate: 128_000, FrameRate: 30, Codec: CodecH264, Profile: "high", GOPSeconds: 4},
	{Name: "1080p", Width: 1920, Height: 1080, VideoBitrate: 4_500_000, AudioBitrate: 192_000, FrameRate: 30, Codec: CodecH264, Profile: "high", GOPSeconds: 4},
	{Name: "1440p", Width: 2560, Height: 1440, VideoBitrate: 9_000_000, AudioBitrate: 192_000, FrameRate: 30, Codec: CodecVP9, Profile: "profile0", GOPSeconds: 4},
	{Name: "2160p", Width: 3840, Height: 2160, VideoBitrate: 18_000_000, AudioBitrate: 192_000, FrameRate: 30, Codec: CodecVP9, Profile: "profile0", GOPSeconds: 4},
}

// All returns a copy of the full ladder.
func All() []Rung {
	out := make([]Rung, len(rungs))
	copy(out, rungs)
	return out
}

// Source describes the uploaded file, as reported by ffprobe.
type Source struct {
	Width      int
	Height     int
	FrameRate  int
	DurationMS int64
	HasAudio   bool
}

// Select returns the rungs to encode for a given source.
//
// Renditions above the source resolution are skipped: upscaling costs encoding
// time and storage and produces a stream that is strictly worse than the
// original at a higher bitrate. The lowest rung is always included even for a
// tiny source, so there is always something to serve on a bad connection.
func Select(src Source) ([]Rung, error) {
	if src.Height <= 0 || src.Width <= 0 {
		return nil, fmt.Errorf("invalid source dimensions %dx%d", src.Width, src.Height)
	}

	var out []Rung
	for _, r := range rungs {
		if r.Height <= src.Height {
			out = append(out, adaptFrameRate(r, src))
		}
	}
	if len(out) == 0 {
		out = append(out, adaptFrameRate(rungs[0], src))
	}
	return out, nil
}

// adaptFrameRate caps a rung's frame rate at the source's.
//
// Encoding 60 fps output from 30 fps input duplicates frames: double the
// bitrate for no visible improvement. High-motion sources above 30 fps keep
// their rate at 720p and above, where the difference is actually perceptible.
func adaptFrameRate(r Rung, src Source) Rung {
	if src.FrameRate <= 0 {
		return r
	}
	if src.FrameRate < r.FrameRate {
		r.FrameRate = src.FrameRate
		return r
	}
	if src.FrameRate > 30 && r.Height >= 720 {
		r.FrameRate = src.FrameRate
		// A higher frame rate needs proportionally more bits to hold quality.
		r.VideoBitrate = r.VideoBitrate * src.FrameRate / 30
	}
	return r
}

// Validate checks the invariants that silently ruin playback when broken.
func Validate(selected []Rung) error {
	if len(selected) == 0 {
		return fmt.Errorf("ladder is empty")
	}

	seen := map[string]bool{}
	for _, r := range selected {
		if seen[r.Name] {
			return fmt.Errorf("duplicate rendition %q", r.Name)
		}
		seen[r.Name] = true

		if r.GOPSeconds <= 0 || SegmentSeconds%r.GOPSeconds != 0 {
			// Segments must begin on a keyframe. If the GOP does not divide the
			// segment duration, players cannot switch renditions cleanly and
			// every adaptation shows a visible glitch.
			return fmt.Errorf("rendition %s: GOP of %ds does not divide the %ds segment",
				r.Name, r.GOPSeconds, SegmentSeconds)
		}
		if r.VideoBitrate <= 0 {
			return fmt.Errorf("rendition %s: non-positive bitrate", r.Name)
		}
		if r.Width%2 != 0 || r.Height%2 != 0 {
			// 4:2:0 chroma subsampling requires even dimensions.
			return fmt.Errorf("rendition %s: %dx%d is not even", r.Name, r.Width, r.Height)
		}
	}

	// Bitrate must increase with resolution, otherwise a player's ABR logic can
	// pick a higher rung that looks worse — and it will, every time.
	sorted := append([]Rung(nil), selected...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Height < sorted[j].Height })
	for i := 1; i < len(sorted); i++ {
		if sorted[i].VideoBitrate <= sorted[i-1].VideoBitrate {
			return fmt.Errorf("rendition %s does not have a higher bitrate than %s",
				sorted[i].Name, sorted[i-1].Name)
		}
	}
	return nil
}

// Names returns the rendition names, lowest first.
func Names(selected []Rung) []string {
	out := make([]string, 0, len(selected))
	for _, r := range selected {
		out = append(out, r.Name)
	}
	return out
}

// EstimatedOutputMinutes is what the Transcoder API bills on, so it is also
// what the cost alert in docs/05-runbook.md watches.
func EstimatedOutputMinutes(selected []Rung, durationMS int64) float64 {
	return float64(len(selected)) * float64(durationMS) / 60000.0
}
