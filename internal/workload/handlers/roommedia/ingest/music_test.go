package ingest

import (
	"testing"

	"github.com/pion/sdp/v3"
)

func TestMusicVideoRefused(t *testing.T) {
	offer := func(kinds ...string) *sdp.SessionDescription {
		description := &sdp.SessionDescription{}
		for index, kind := range kinds {
			media := &sdp.MediaDescription{MediaName: sdp.MediaName{Media: kind}}
			media.WithValueAttribute("mid", string(rune('0'+index)))
			description.MediaDescriptions = append(description.MediaDescriptions, media)
		}
		return description
	}
	cases := []struct {
		header string
		kinds  []string
		want   bool
	}{
		{"0=music", []string{"audio"}, false},
		{"0=camera,1=music", []string{"video", "video"}, true},
		{"0=custom", []string{"video"}, false},
		{"", []string{"audio", "video"}, false},
	}
	for _, item := range cases {
		if got := musicVideo(item.header, offer(item.kinds...)); got != item.want {
			t.Errorf("%q %v: %t", item.header, item.kinds, got)
		}
	}
}
