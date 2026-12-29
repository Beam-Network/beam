package actionrun

import (
	"slices"
	"strings"
	"unicode"
)

func gpuModelTokens(model string) []string {
	return strings.FieldsFunc(strings.ToLower(model), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func GPUModelMatches(model, wanted string) bool {
	have, want := gpuModelTokens(model), gpuModelTokens(wanted)
	if len(want) == 0 {
		return false
	}
	for start := 0; start+len(want) <= len(have); start++ {
		if slices.Equal(have[start:start+len(want)], want) {
			return true
		}
	}
	return false
}
