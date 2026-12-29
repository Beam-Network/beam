package transcode

import (
	"bytes"
	"fmt"
	"image/color"
	"image/jpeg"
	"slices"
	"strings"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/sfnt"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func overlaps(a, b rect) bool {
	return a.x < b.x+b.w && b.x < a.x+a.w && a.y < b.y+b.h && b.y < a.y+a.h
}

func inside(r rect, width, height int) bool {
	return r.x >= 0 && r.y >= 0 && r.x+r.w <= width && r.y+r.h <= height
}

func TestGridPlacesTiles(t *testing.T) {
	if got := gridPlaces(1, 1280, 720, 8); !slices.Equal(got, []rect{{0, 0, 1280, 720}}) {
		t.Fatalf("one tile at %v, want the whole frame", got)
	}
	for n := 2; n <= maxTiles; n++ {
		places := gridPlaces(n, 1920, 1080, 12)
		if len(places) != n {
			t.Fatalf("%d tiles placed for %d", len(places), n)
		}
		rows := map[int]bool{}
		for i, place := range places {
			rows[place.y] = true
			if !inside(place, 1920, 1080) || place.w%2 != 0 || place.h%2 != 0 {
				t.Fatalf("%d tiles: tile %d at %+v", n, i, place)
			}
			if ratio := float64(place.w) / float64(place.h); ratio < 16.0/9-0.02 || ratio > 16.0/9+0.02 {
				t.Fatalf("%d tiles: tile %d is %dx%d, want 16:9", n, i, place.w, place.h)
			}
			for _, other := range places[:i] {
				if overlaps(place, other) {
					t.Fatalf("%d tiles: tile %d at %+v overlaps %+v", n, i, place, other)
				}
			}
		}
		if _, want := gridShape(n); len(rows) != want {
			t.Fatalf("%d tiles in %d rows, want %d", n, len(rows), want)
		}
	}
	shared := layout{screen: "s", tiles: make([]tile, stripTiles)}
	screen, strip := shared.places(1280, 720, 8)
	if screen != (rect{0, 0, 1024, 720}) {
		t.Fatalf("the screen share at %+v, want the frame left of the strip", screen)
	}
	for i, place := range strip {
		if !inside(place, 1280, 720) || overlaps(place, screen) {
			t.Fatalf("strip tile %d at %+v", i, place)
		}
	}
	if alone, _ := (layout{screen: "s"}).places(1280, 720, 8); alone != (rect{0, 0, 1280, 720}) {
		t.Fatalf("a screen share without speakers at %+v, want the frame", alone)
	}
}

func TestLayoutShowsEverySpeaker(t *testing.T) {
	c, _ := testComposer(t)
	join(t, c, "p3", "Linus", 3)
	join(t, c, "p1", "Ada Lovelace", 1)
	join(t, c, "p2", "", 2)
	join(t, c, "listener", "Lurker", 4)
	join(t, c, "dj", "DJ", 0)
	music := microphone("music", "dj")
	music.Source = "music"
	publish(t, c, music)
	custom := camera("a-custom", "p1")
	custom.Source = "custom"
	publish(t, c, custom)
	publish(t, c, camera("cam1", "p1"))
	publish(t, c, microphone("mic2", "p2"))
	muted := camera("cam3", "p3")
	muted.Muted = true
	publish(t, c, muted)
	c.mu.Lock()
	got := c.desiredLayout()
	c.mu.Unlock()
	want := layout{tiles: []tile{{"p1", "Ada Lovelace", "cam1"}, {"p2", guestName, ""}, {"p3", "Linus", ""}}}
	if !got.equal(want) {
		t.Fatalf("layout %s, want %s", got.describe(), want.describe())
	}
	mute(t, c, muted, false)
	c.mu.Lock()
	got = c.desiredLayout()
	c.mu.Unlock()
	if got.tiles[2].camera != "cam3" {
		t.Fatalf("a camera turned on is not shown: %s", got.describe())
	}
	send(t, c, mc.TrackUnpublishedEvent{EventHeader: mc.EventHeader{Type: "track_unpublished"}, TrackID: "cam1", ParticipantID: "p1"})
	c.mu.Lock()
	got = c.desiredLayout()
	c.mu.Unlock()
	if got.tiles[0].camera != "a-custom" {
		t.Fatalf("a speaker without a camera does not show its custom video: %s", got.describe())
	}
}

func TestLayoutKeepsTheSpeakersWhoSpokeLast(t *testing.T) {
	c, _ := testComposer(t)
	ids := []string{"p0", "p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8", "p9", "p10"}
	for i, id := range ids {
		join(t, c, id, id, int64(i))
		publish(t, c, microphone("mic-"+id, id))
	}
	c.mu.Lock()
	c.spoke["p9"], c.spoke["p10"], c.spoke["p4"] = 3000, 2000, 1000
	got := c.desiredLayout()
	c.mu.Unlock()
	var shown []string
	for _, tile := range got.tiles {
		shown = append(shown, tile.participant)
	}

	if want := []string{"p0", "p1", "p2", "p3", "p4", "p5", "p6", "p9", "p10"}; !slices.Equal(shown, want) {
		t.Fatalf("tiles %v, want %v", shown, want)
	}
	first := camera("screen1", "p0")
	first.Source = "screen"
	second := camera("screen2", "p5")
	second.Source = "screen"
	publish(t, c, first)
	publish(t, c, second)
	c.mu.Lock()
	got = c.desiredLayout()
	c.mu.Unlock()
	shown = shown[:0]
	for _, tile := range got.tiles {
		shown = append(shown, tile.participant)
	}
	if got.screen != "screen2" || !slices.Equal(shown, []string{"p0", "p4", "p9", "p10"}) {
		t.Fatalf("with two screen shares: %s, want screen2 beside p0, p4, p9 and p10", got.describe())
	}
}

func TestLayoutShowsACameraWhileItsFeedIsReady(t *testing.T) {
	c, _ := testComposer(t)
	join(t, c, "p1", "Ada", 1)
	publish(t, c, camera("cam", "p1"))
	cameraOf := func(now int64) string {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.targetLayout(now).tiles[0].camera
	}
	if got := cameraOf(0); got != "" {
		t.Fatalf("a camera that sent nothing is shown (%q)", got)
	}
	q := layerSlot(c, "cam", 0)
	c.onVideoFrame(q, videoFrame{at: 100, codec: "vp8", data: videoData(0, 100)}, 100)
	if got := cameraOf(100); got != "" {
		t.Fatal("a camera without a key frame is shown")
	}
	c.onVideoFrame(q, videoFrame{at: 140, key: true, codec: "vp8", data: videoData(0, 140)}, 140)
	if got := cameraOf(140 + videoStallMS - 1); got != "cam" {
		t.Fatal("a camera that sent a key frame is not shown")
	}
	if got := cameraOf(140 + videoStallMS); got != "" {
		t.Fatal("a camera that stopped sending is still shown")
	}
	c.hasVideo = false
	if got := c.targetLayout(0); len(got.tiles) != 0 {
		t.Fatalf("a composition without video renditions lays out %s", got.describe())
	}
}

func near(got color.Color, want color.RGBA) bool {
	r, g, b, _ := got.RGBA()
	close := func(a uint32, b uint8) bool { return int(a>>8)-int(b) <= 12 && int(b)-int(a>>8) <= 12 }
	return close(r, want.R) && close(g, want.G) && close(b, want.B)
}

func TestDrawStageDrawsTheLook(t *testing.T) {
	l := layout{tiles: []tile{{"p1", "Robin Hale", ""}, {"p2", "Sam Okafor", ""}, {"p3", "Lea Martin", "cam3"}, {"p4", "Jun Kim", ""}}}
	screen, places := l.places(1280, 720, scaled(tileGap, 720))
	if want := gridPlaces(4, 1280, 720, 6); !slices.Equal(places, want) || places[0].h != 350 || places[1].x-places[0].x-places[0].w != 6 {
		t.Fatalf("the tiles are at %v, want a 2×2 grid 6 pixels apart", places)
	}
	img, tags := paintStage(1280, 720, l, screen, places)
	is := func(x, y int, want color.RGBA, what string) {
		t.Helper()
		if got := img.RGBAAt(x, y); got != want {
			t.Fatalf("%s at (%d, %d) is %v, want %v", what, x, y, got, want)
		}
	}
	is(2, 2, stageColor, "the stage")
	parsed, err := interFont()
	if err != nil {
		t.Fatal(err)
	}
	face, err := newFace(parsed, tagTextSize)
	if err != nil {
		t.Fatal(err)
	}
	defer face.Close()
	for i, place := range places {
		tile := l.tiles[i]
		is(place.x, place.y, borderColor, "a tile's square corner")
		is(place.x+place.w-1, place.y+place.h/2, borderColor, "a tile's border")
		is(place.x+1, place.y+1, tileColor, "inside a tile's border")
		if got := insideBorder(place, 1280, 720); got != (rect{place.x + 1, place.y + 1, place.w - 2, place.h - 2}) {
			t.Fatalf("a camera covers %+v of tile %+v, want the inside of its border", got, place)
		}
		size := place.h * initialsSide / initialsTileHeight
		x, y := place.x+(place.w-size)/2, place.y+(place.h-size)/2
		if size != 115 {
			t.Fatalf("the initials' square is %d pixels in a tile %d high, want 115", size, place.h)
		}
		is(x+2, y+2, initialsFill, "the corner of a tile's initials")
		is(x-1, y+size/2, tileColor, "beside a tile's initials")
		lit := 0
		for py := y; py < y+size; py++ {
			for px := x; px < x+size; px++ {
				if img.RGBAAt(px, py) == initialsColor {
					lit++
				}
			}
		}
		if lit < 100 {
			t.Fatalf("tile %d's initials show %d pixels of their colour", i, lit)
		}
		name := newNameTag(face, tile.name, place, 720)
		box := name.box
		if left, bottom := box.x-place.x, place.y+place.h-box.y-box.h; left < 11 || left > 12 || bottom < 11 || bottom > 12 || box.h != 28 {
			t.Fatalf("tile %d's tag at %+v in %+v, want 28 pixels high, 10 pixels inside the border's bottom left", i, box, place)
		}
		if text := font.MeasureString(face, tile.name).Ceil(); box.w < text+2*tagPaddingX || box.w > text+2*tagPaddingX+1 {
			t.Fatalf("tile %d's tag is %d pixels wide for a name of %d, want 9 pixels each side", i, box.w, text)
		}
		is(box.x, box.y, tagColor, "a tag")
		is(box.x-1, box.y, tileColor, "beside a tag")
		lit = 0
		for py := box.y; py < box.y+box.h; py++ {
			for px := box.x; px < box.x+box.w; px++ {
				if c := img.RGBAAt(px, py); c.R > 200 && c.G > 180 {
					lit++
				}
			}
		}
		if name.text != tile.name || lit < 30 {
			t.Fatalf("tile %d's tag shows %q with %d lit pixels, want %q", i, name.text, lit, tile.name)
		}
		tag := tags[i]
		if tile.camera == "" {
			if tag != nil {
				t.Fatalf("tile %d without a camera has a tag in the band", i)
			}
			continue
		}
		if tag == nil || tag.x != box.x || tag.y != box.y || tag.from.w != box.w || tag.from.h != box.h ||
			tag.from.y < 720 || tag.from.x%16 != 0 || tag.from.y%16 != 0 {
			t.Fatalf("camera tile %d's tag in the band is %+v, want the tag at %+v, 16-pixel aligned under the frame", i, tag, box)
		}
		for py := range box.h {
			for px := range box.w {
				if img.RGBAAt(tag.from.x+px, tag.from.y+py) != img.RGBAAt(box.x+px, box.y+py) {
					t.Fatalf("camera tile %d's tag in the band differs from its tag on the frame at (%d, %d)", i, px, py)
				}
			}
		}
	}
	if height := img.Rect.Dy(); height <= 720 || height%16 != 0 {
		t.Fatalf("the picture is %d pixels high, want the frame and a band of whole 16-pixel rows", height)
	}
	stage := drawStage(1280, 720, l, screen, places)
	picture, err := jpeg.Decode(bytes.NewReader(stage.jpeg))
	if err != nil {
		t.Fatal(err)
	}
	if picture.Bounds() != img.Rect || stage.height != img.Rect.Dy() {
		t.Fatalf("the JPEG is %v (height %d), want %v", picture.Bounds(), stage.height, img.Rect)
	}

	alone := rect{0, 0, 1280, 720}
	if got := insideBorder(alone, 1280, 720); got != alone {
		t.Fatalf("a camera alone covers %+v, want the frame", got)
	}
	if picture, _ := paintStage(1280, 720, layout{tiles: l.tiles[:1]}, rect{}, []rect{alone}); picture.RGBAAt(0, 0) != tileColor {
		t.Fatalf("a speaker alone is drawn with a border")
	}
}

func TestNamesHaveTheirLetters(t *testing.T) {
	parsed, err := interFont()
	if err != nil {
		t.Fatal(err)
	}
	var buffer sfnt.Buffer
	for _, name := range []string{"Robin Hale", "Élodie Roy", "Борис Пастернак", "Ελένη Παππά"} {
		for _, r := range name + initials(name) {
			if index, err := parsed.GlyphIndex(&buffer, r); err != nil || index == 0 {
				t.Fatalf("the look's font lacks %q of %q", r, name)
			}
		}
	}
}

func TestNamesFitTheirTile(t *testing.T) {
	for name, want := range map[string]string{"Ada Lovelace": "AL", "plato": "P", "Jean Luc Picard": "JP", "  ": "", "élodie roy": "ÉR"} {
		if got := initials(name); got != want {
			t.Errorf("initials(%q) = %q, want %q", name, got, want)
		}
	}
	parsed, err := interFont()
	if err != nil {
		t.Fatal(err)
	}
	face, err := newFace(parsed, tagTextSize)
	if err != nil {
		t.Fatal(err)
	}
	defer face.Close()
	long := strings.Repeat("Bartholomew ", 10)
	if cut := fitText(face, long, 200); !strings.HasSuffix(cut, "…") || font.MeasureString(face, cut).Ceil() > 200 {
		t.Fatalf("a long name is cut to %q", cut)
	}
	if got := fitText(face, "Ada", 200); got != "Ada" {
		t.Fatalf("a short name is cut to %q", got)
	}

	var grid layout
	for i := range maxTiles {
		camera := ""
		if i%2 == 1 {
			camera = fmt.Sprintf("cam%d", i)
		}
		grid.tiles = append(grid.tiles, tile{fmt.Sprintf("p%d", i), long, camera})
	}
	strip := layout{screen: "s", tiles: grid.tiles[:stripTiles]}
	for _, l := range []layout{grid, strip} {
		screen, places := l.places(1280, 720, scaled(tileGap, 720))
		img, _ := paintStage(1280, 720, l, screen, places)
		for i, place := range places {
			for y := place.y; y < place.y+place.h; y++ {
				for _, x := range []int{place.x - 1, place.x + place.w} {
					if c := img.RGBAAt(x, y); c.R > 128 && c.G > 128 && c.B > 128 {
						t.Fatalf("tile %d's name spills out of %+v at (%d, %d)", i, place, x, y)
					}
				}
			}
			name := newNameTag(face, long, place, 720)
			if !strings.HasSuffix(name.text, "…") || name.box.x+name.box.w > place.x+place.w-tagInset ||
				font.MeasureString(face, name.text).Ceil() > name.box.w-2*tagPaddingX {
				t.Fatalf("a long name's tag is %q at %+v in %+v", name.text, name.box, place)
			}
		}
	}
}

func TestCompositionWithoutVideoHasNoPicture(t *testing.T) {
	ladder := mc.TranscodeLadder{Audio: testLadder.Audio}
	c := newComposer(&Role{ladder: &ladder}, mc.TopologyNode{})
	c.audioMIDs, c.slots["a0"] = []string{"a0"}, newAudioSlot(audioTrackBase)
	run := c.program(layoutSwitch{at: 100})
	if run.picture != nil || run.composePlan() != nil {
		t.Fatal("a composition without video renditions composes a picture")
	}
	for _, track := range run.tracks() {
		if track.video {
			t.Fatalf("a composition without video renditions declares video track %d", track.number)
		}
	}
}
