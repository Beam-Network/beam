package transcode

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"unicode"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const pictureQuality = 90

type stagePicture struct {
	jpeg   []byte
	height int
	tags   []*bandTag
}

type bandTag struct {
	from rect
	x, y int
}

func drawStage(width, height int, l layout, screen rect, places []rect) stagePicture {
	img, tags := paintStage(width, height, l, screen, places)
	out := stagePicture{height: img.Rect.Dy(), tags: tags}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, img, &jpeg.Options{Quality: pictureQuality}); err == nil {
		out.jpeg = encoded.Bytes()
	}
	return out
}

func paintStage(width, height int, l layout, screen rect, places []rect) (*image.RGBA, []*bandTag) {
	names := make([]*nameTag, len(l.tiles))
	var tagFace font.Face
	if parsed, err := interFont(); err == nil {
		if tagFace, err = newFace(parsed, float64(tagTextSize*height)/720); err == nil {
			defer tagFace.Close()
			for i, tile := range l.tiles {
				names[i] = newNameTag(tagFace, tile.name, places[i], height)
			}
		}
	}
	tags := make([]*bandTag, len(l.tiles))
	band := tagBand{top: align16(height), width: width}
	for i, name := range names {
		if name != nil && l.tiles[i].camera != "" {
			tags[i] = &bandTag{from: band.add(name.box.w, name.box.h), x: name.box.x, y: name.box.y}
		}
	}
	pictureHeight := height
	if band.used {
		pictureHeight = band.bottom()
	}
	img := image.NewRGBA(image.Rect(0, 0, width, pictureHeight))
	fillRect(img, rect{0, 0, width, pictureHeight}, stageColor)
	if l.screen != "" {
		fillRect(img, screen, color.RGBA{0, 0, 0, 0xff})
	}
	for i, tile := range l.tiles {
		place := places[i]
		fillRect(img, place, borderColor)
		fillRect(img, insideBorder(place, width, height), tileColor)
		size := max(24, place.h*initialsSide/initialsTileHeight)
		x, y := place.x+(place.w-size)/2, place.y+(place.h-size)/2
		fillRect(img, rect{x, y, size, size}, initialsFill)
		drawInitials(img, initials(tile.name), float64(size*initialsTextSize)/initialsSide,
			float64(x)+float64(size)/2, float64(y)+float64(size)/2)
		if names[i] != nil {
			names[i].draw(img, tagFace, names[i].box)
		}
	}
	for i, tag := range tags {
		if tag != nil {
			names[i].draw(img, tagFace, tag.from)
		}
	}
	return img, tags
}

func insideBorder(place rect, width, height int) rect {
	if place.w >= width && place.h >= height {
		return place
	}
	border := max(1, scaled(tileBorder, height))
	return rect{place.x + border, place.y + border, place.w - 2*border, place.h - 2*border}
}

type nameTag struct {
	box  rect
	text string
}

func newNameTag(face font.Face, name string, place rect, height int) *nameTag {
	inset := scaled(tileBorder+tagInset, height)
	paddingX, paddingY := scaled(tagPaddingX, height), scaled(tagPaddingY, height)
	text := fitText(face, name, place.w-2*inset-2*paddingX)
	w := evenUp(font.MeasureString(face, text).Ceil() + 2*paddingX)
	h := evenUp(scaled(tagLineHeight, height) + 2*paddingY)
	return &nameTag{box: rect{evenUp(place.x + inset), even(place.y + place.h - inset - h), w, h}, text: text}
}

func (t *nameTag) draw(img *image.RGBA, face font.Face, box rect) {
	fillRect(img, box, tagColor)
	padding := (box.w - font.MeasureString(face, t.text).Ceil()) / 2
	drawText(img, face, t.text, fixed.I(box.x+padding), float64(box.y)+float64(box.h)/2, nameColor)
}

type tagBand struct {
	top, width      int
	x, y, rowHeight int
	used            bool
}

func (b *tagBand) add(w, h int) rect {
	if b.x > 0 && b.x+w > b.width {
		b.x, b.y, b.rowHeight = 0, b.y+b.rowHeight, 0
	}
	at := rect{b.x, b.top + b.y, w, h}
	b.x += align16(w)
	b.rowHeight = max(b.rowHeight, align16(h))
	b.used = true
	return at
}

func (b *tagBand) bottom() int { return b.top + b.y + b.rowHeight }

func align16(n int) int { return (n + 15) &^ 15 }

func evenUp(n int) int { return even(n + 1) }

func initials(name string) string {
	words := strings.Fields(name)
	if len(words) == 0 {
		return ""
	}
	first := func(word string) string {
		for _, r := range word {
			return string(unicode.ToUpper(r))
		}
		return ""
	}
	out := first(words[0])
	if len(words) > 1 {
		out += first(words[len(words)-1])
	}
	return out
}

func newFace(parsed *opentype.Font, size float64) (font.Face, error) {
	return opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
}

func drawInitials(img *image.RGBA, text string, size, cx, cy float64) {
	parsed, err := interFont()
	if err != nil {
		return
	}
	face, err := newFace(parsed, size)
	if err != nil {
		return
	}
	defer face.Close()
	drawText(img, face, text, fixed.Int26_6(cx*64)-font.MeasureString(face, text)/2, cy, initialsColor)
}

func drawText(img *image.RGBA, face font.Face, text string, x fixed.Int26_6, cy float64, ink color.RGBA) {
	metrics := face.Metrics()
	drawer := font.Drawer{Dst: img, Src: image.NewUniform(ink), Face: face}
	drawer.Dot = fixed.Point26_6{X: x, Y: fixed.Int26_6(cy*64) + (metrics.Ascent-metrics.Descent)/2}
	drawer.DrawString(text)
}

func fitText(face font.Face, text string, maxWidth int) string {
	limit := fixed.I(maxWidth)
	if font.MeasureString(face, text) <= limit {
		return text
	}
	runes := []rune(text)
	for len(runes) > 0 {
		runes = runes[:len(runes)-1]
		cut := strings.TrimRightFunc(string(runes), unicode.IsSpace) + "…"
		if font.MeasureString(face, cut) <= limit {
			return cut
		}
	}
	return ""
}

func fillRect(img *image.RGBA, r rect, ink color.RGBA) {
	for y := max(r.y, 0); y < min(r.y+r.h, img.Rect.Dy()); y++ {
		for x := max(r.x, 0); x < min(r.x+r.w, img.Rect.Dx()); x++ {
			img.SetRGBA(x, y, ink)
		}
	}
}
