package transcode

import (
	_ "embed"
	"sync"

	"golang.org/x/image/font/opentype"
)

//go:embed fonts/inter/Inter-Medium.ttf
var interMedium []byte

var interFont = sync.OnceValues(func() (*opentype.Font, error) { return opentype.Parse(interMedium) })
