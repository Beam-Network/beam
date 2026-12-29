package transcode

import (
	"slices"
	"testing"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

func TestPlanEncodersKeepsCPULaddersOffNVENC(t *testing.T) {
	config := broadcast.TranscodeConfig{CPUMaxHeight: 360}
	video := func(id string, width, height, fps int64) mc.VideoRendition {
		return mc.VideoRendition{RenditionID: id, Codec: "h264", Width: width, Height: height, FPSMax: fps, BitrateBPS: 2_500_000}
	}
	cases := []struct {
		name     string
		ladder   mc.TranscodeLadder
		gpu      bool
		want     []bool
		sessions int
	}{
		{"cpu ladder with a GPU", mc.TranscodeLadder{Video: []mc.VideoRendition{video("720p", 1280, 720, 30), video("360p", 640, 360, 30)}}, true, []bool{false, false}, 0},
		{"portrait cpu ladder with a GPU", mc.TranscodeLadder{Video: []mc.VideoRendition{video("720p", 720, 1280, 30)}}, true, []bool{false}, 0},
		{"gpu ladder with a GPU", mc.TranscodeLadder{Video: []mc.VideoRendition{video("720p", 1280, 720, 60), video("360p", 640, 360, 30)}}, true, []bool{true, false}, 1},
		{"gpu ladder without a GPU", mc.TranscodeLadder{Video: []mc.VideoRendition{video("1080p", 1920, 1080, 30)}}, false, []bool{false}, 0},
	}
	for _, c := range cases {
		plan := planEncoders(&c.ladder, config, c.gpu)
		if !slices.Equal(plan.gpu, c.want) || plan.sessions != c.sessions {
			t.Errorf("%s: NVENC renditions %v with %d sessions, want %v with %d", c.name, plan.gpu, plan.sessions, c.want, c.sessions)
		}
	}
}
