package roomworkloads

import (
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestNominalNeedCountsLadderEncoderSessions(t *testing.T) {
	video := func(id, codec string, width, height, fps int64) mediacontracts.VideoRendition {
		return mediacontracts.VideoRendition{RenditionID: id, Codec: codec, Width: width, Height: height, FPSMax: fps, BitrateBPS: 2_500_000}
	}
	audio := []mediacontracts.AudioRendition{{RenditionID: "audio", Codec: "aac", BitrateBPS: 128_000, Channels: 2, SampleRate: 48_000}}
	source := mediacontracts.SourceLadder()
	cases := []struct {
		name   string
		ladder *mediacontracts.TranscodeLadder
		want   int64
	}{
		{"cpu ladder 720p30", &mediacontracts.TranscodeLadder{Video: []mediacontracts.VideoRendition{video("720p", "h264", 1280, 720, 30)}, Audio: audio, GOPMS: 2000}, 0},
		{"cpu ladder 720p30 and 360p30", &mediacontracts.TranscodeLadder{Video: []mediacontracts.VideoRendition{
			video("720p", "h264", 1280, 720, 30), video("360p", "h264", 640, 360, 30)}, Audio: audio, GOPMS: 2000}, 0},
		{"gpu ladder 720p60 and 360p30", &mediacontracts.TranscodeLadder{Video: []mediacontracts.VideoRendition{
			video("720p", "h264", 1280, 720, 60), video("360p", "h264", 640, 360, 30)}, Audio: audio, GOPMS: 2000}, 2},
		{"gpu ladder 1080p30", &mediacontracts.TranscodeLadder{Video: []mediacontracts.VideoRendition{video("1080p", "h264", 1920, 1080, 30)}, Audio: audio, GOPMS: 2000}, 1},
		{"source ladder", &source, 0},
		{"audio-only ladder", &mediacontracts.TranscodeLadder{Video: []mediacontracts.VideoRendition{}, Audio: audio, GOPMS: 2000}, 0},
		{"unknown ladder", nil, 1},
	}
	for _, c := range cases {
		_, got := nominalNeed(MediaPolicy{}, mediacontracts.RoleTranscode, "transcode-1", &mediacontracts.Topology{Ladder: c.ladder})
		if got != c.want {
			t.Errorf("%s: %d NVENC sessions, want %d", c.name, got, c.want)
		}
	}
}
