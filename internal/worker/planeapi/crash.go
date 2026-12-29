package planeapi

import (
	"bytes"
	"regexp"
	"strings"
)

func CrashedExecution(output []byte) string {
	_, id := crashLabel(output)
	return id
}

func crashLabel(output []byte) (int, string) {
	start := lastIndexAtLineStart(output, "panic: ")
	if fatal := lastIndexAtLineStart(output, "fatal error: "); fatal > start {
		start = fatal
	}
	if start < 0 {
		return 0, ""
	}
	for _, line := range strings.Split(string(output[start:]), "\n") {
		if !strings.HasPrefix(line, "goroutine ") || !strings.HasSuffix(line, ":") {
			continue
		}

		if match := executionLabel.FindStringSubmatch(line); match != nil {
			return start, match[1]
		}
		return start, ""
	}
	return start, ""
}

var executionLabel = regexp.MustCompile(`[{ ]"?` + ExecutionLabel + `"?: "?([^",}\]\s]+)"?`)

func lastIndexAtLineStart(output []byte, prefix string) int {
	for end := len(output); end > 0; {
		index := bytes.LastIndex(output[:end], []byte(prefix))
		if index < 0 {
			return -1
		}
		if index == 0 || output[index-1] == '\n' {
			return index
		}
		end = index
	}
	return -1
}
