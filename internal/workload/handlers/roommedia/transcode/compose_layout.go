package transcode

import (
	"slices"
	"sort"
	"strings"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

const (
	maxTiles   = 9
	stripTiles = 4
	guestName  = "Guest"
)

type tile struct {
	participant string
	name        string
	camera      string
}

type layout struct {
	screen string
	tiles  []tile
}

func (l layout) equal(other layout) bool {
	return l.screen == other.screen && slices.Equal(l.tiles, other.tiles)
}

func (l layout) videos() []string {
	var out []string
	if l.screen != "" {
		out = append(out, l.screen)
	}
	for _, tile := range l.tiles {
		if tile.camera != "" {
			out = append(out, tile.camera)
		}
	}
	return out
}

func (l layout) cameraCount() int {
	count := 0
	for _, tile := range l.tiles {
		if tile.camera != "" {
			count++
		}
	}
	return count
}

type rect struct{ x, y, w, h int }

func (l layout) places(width, height, gap int) (rect, []rect) {
	if l.screen == "" {
		return rect{}, gridPlaces(len(l.tiles), width, height, gap)
	}
	if len(l.tiles) == 0 {
		return rect{0, 0, width, height}, nil
	}
	strip := even(width / 5)
	screen := rect{0, 0, width - strip, height}
	w := even(strip - 2*gap)
	h := even(w * 9 / 16)
	total := len(l.tiles)*h + (len(l.tiles)-1)*gap
	y := (height - total) / 2
	tiles := make([]rect, len(l.tiles))
	for i := range tiles {
		tiles[i] = rect{width - strip + gap, y + i*(h+gap), w, h}
	}
	return screen, tiles
}

func gridShape(n int) (int, int) {
	switch {
	case n <= 1:
		return 1, 1
	case n == 2:
		return 2, 1
	case n <= 4:
		return 2, 2
	case n <= 6:
		return 3, 2
	default:
		return 3, 3
	}
}

func gridPlaces(n, width, height, gap int) []rect {
	if n == 0 {
		return nil
	}
	if n == 1 {
		return []rect{{0, 0, width, height}}
	}
	cols, rows := gridShape(n)
	w := (width - (cols+1)*gap) / cols
	h := (height - (rows+1)*gap) / rows
	if w*9 > h*16 {
		w = h * 16 / 9
	} else {
		h = w * 9 / 16
	}
	w, h = even(w), even(h)
	top := (height - rows*h - (rows-1)*gap) / 2
	out := make([]rect, 0, n)
	for row := range rows {
		count := min(cols, n-row*cols)
		left := (width - count*w - (count-1)*gap) / 2
		for col := range count {
			out = append(out, rect{left + col*(w+gap), top + row*(h+gap), w, h})
		}
	}
	return out
}

func even(n int) int { return n &^ 1 }

func canvasSize(ladder *mc.TranscodeLadder) (int, int) {
	width, height := int64(1280), int64(720)
	for _, rendition := range ladder.Video {
		width, height = max(width, rendition.Width), max(height, rendition.Height)
	}
	return int(width), int(height)
}

func showable(track mc.Track) bool {
	return track.Kind == "video" && !track.Muted && (track.Codec == "vp8" || track.Codec == "vp9" || track.Codec == "h264")
}

func (c *composer) desiredLayout() layout {
	speakers := map[string]bool{}
	cameras := map[string]string{}
	var screens []mc.Track
	for _, track := range c.tracks {
		if track.Source != "music" {
			speakers[track.ParticipantID] = true
		}
		if !showable(track) {
			continue
		}
		switch track.Source {
		case "screen":
			screens = append(screens, track)
		case "camera", "custom":
			current, ok := cameras[track.ParticipantID]
			if !ok || track.Source == "camera" && (c.tracks[current].Source != "camera" || track.TrackID < current) ||
				track.Source == "custom" && c.tracks[current].Source == "custom" && track.TrackID < current {
				cameras[track.ParticipantID] = track.TrackID
			}
		}
	}
	var out layout
	if len(screens) > 0 {
		sort.Slice(screens, func(i, j int) bool {
			return c.joinedBefore(screens[i].ParticipantID, screens[j].ParticipantID)
		})
		out.screen = screens[len(screens)-1].TrackID
	}
	ids := make([]string, 0, len(speakers))
	for id := range speakers {
		ids = append(ids, id)
	}
	limit := maxTiles
	if out.screen != "" {
		limit = stripTiles
	}
	if len(ids) > limit {
		sort.Slice(ids, func(i, j int) bool {
			if left, right := c.spoke[ids[i]], c.spoke[ids[j]]; left != right {
				return left > right
			}
			return c.joinedBefore(ids[i], ids[j])
		})
		ids = ids[:limit]
	}
	sort.Slice(ids, func(i, j int) bool { return c.joinedBefore(ids[i], ids[j]) })
	for _, id := range ids {
		out.tiles = append(out.tiles, tile{participant: id, name: c.displayName(id), camera: cameras[id]})
	}
	return out
}

func (c *composer) targetLayout(now int64) layout {
	if !c.hasVideo {
		return layout{}
	}
	out := c.desiredLayout()
	ready := func(id string) string {
		if feed := c.feeds[id]; feed != nil && feed.ready(now) {
			return id
		}
		return ""
	}
	out.screen = ready(out.screen)
	tiles := slices.Clone(out.tiles)
	for i := range tiles {
		tiles[i].camera = ready(tiles[i].camera)
	}
	out.tiles = tiles
	return out
}

func (c *composer) wantedFeeds() []feedWant {
	if !c.hasVideo {
		return nil
	}
	desired := c.desiredLayout()
	screen, places := c.places(desired)
	var out []feedWant
	if desired.screen != "" {
		out = append(out, feedWant{track: c.tracks[desired.screen], width: int64(screen.w), layers: 3})
	}
	layers := 2
	if desired.screen == "" && len(desired.tiles) == 1 {
		layers = 3
	}
	for i, tile := range desired.tiles {
		if tile.camera != "" {
			out = append(out, feedWant{track: c.tracks[tile.camera], width: int64(places[i].w), layers: layers})
		}
	}
	return out
}

func (c *composer) joinedBefore(left, right string) bool {
	a, b := c.participants[left].JoinedAtMS, c.participants[right].JoinedAtMS
	if a != b {
		return a < b
	}
	return left < right
}

func (c *composer) displayName(id string) string {
	if name := c.participants[id].Name; name != nil {
		if trimmed := strings.TrimSpace(*name); trimmed != "" {
			return trimmed
		}
	}
	return guestName
}

func (c *composer) places(l layout) (rect, []rect) {
	return l.places(c.width, c.height, scaled(tileGap, c.height))
}

type composePlan struct {
	width, height int
	videos        []composedVideo
}

type composedVideo struct {
	place  rect
	hidden int
	tag    *bandTag
}
