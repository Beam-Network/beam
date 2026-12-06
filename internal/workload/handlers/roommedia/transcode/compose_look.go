package transcode

import (
	"image/color"
	"math"
)

var (
	stageColor    = color.RGBA{0x11, 0x11, 0x11, 0xff}
	tileColor     = color.RGBA{0x1c, 0x1c, 0x1c, 0xff}
	borderColor   = color.RGBA{0x2c, 0x2c, 0x2c, 0xff}
	tagColor      = color.RGBA{0x00, 0x00, 0x00, 0xff}
	nameColor     = color.RGBA{0xf2, 0xf2, 0xf2, 0xff}
	initialsFill  = color.RGBA{0x3a, 0x3a, 0x3a, 0xff}
	initialsColor = color.RGBA{0xf2, 0xf2, 0xf2, 0xff}
)

const (
	tileGap    = 6
	tileBorder = 1
)

const (
	initialsSide       = 116
	initialsTileHeight = 351
	initialsTextSize   = 42
)

const (
	tagTextSize   = 16
	tagLineHeight = 22
	tagPaddingX   = 9
	tagPaddingY   = 3
	tagInset      = 10
)

func scaled(size, height int) int {
	return int(math.Round(float64(size) * float64(height) / 720))
}
