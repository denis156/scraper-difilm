package stream

import (
	"bytes"
	"regexp"
	"strings"
)

var srtTimestampRe = regexp.MustCompile(`(\d{1,2}:\d{2}:\d{2}),(\d{3})(\s*-->\s*)(\d{1,2}:\d{2}:\d{2}),(\d{3})`)

// toWebVTT normalizes an upstream subtitle to WebVTT. It accepts WebVTT as-is
// and converts SubRip (SRT) timestamps and cue indexes.
func toWebVTT(body []byte) ([]byte, bool) {
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	text := strings.ReplaceAll(string(body), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, false
	}
	firstLine := trimmed
	if i := strings.IndexByte(firstLine, '\n'); i >= 0 {
		firstLine = firstLine[:i]
	}
	firstLine = strings.TrimSpace(firstLine)
	if firstLine == "WEBVTT" || strings.HasPrefix(firstLine, "WEBVTT ") || strings.HasPrefix(firstLine, "WEBVTT\t") {
		return []byte(trimmed + "\n"), true
	}
	if !strings.Contains(text, "-->") {
		return nil, false
	}
	return []byte(srtToVTT(text)), true
}

func srtToVTT(text string) string {
	lines := strings.Split(text, "\n")
	var out strings.Builder
	out.WriteString("WEBVTT\n\n")
	for i, line := range lines {
		line = strings.TrimRight(line, " \t")
		// Drop SubRip numeric sequence lines that directly precede a cue.
		if isDigitsOnly(strings.TrimSpace(line)) && i+1 < len(lines) && strings.Contains(lines[i+1], "-->") {
			continue
		}
		if strings.Contains(line, "-->") {
			line = srtTimestampRe.ReplaceAllString(line, "$1.$2$3$4.$5")
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return strings.TrimRight(out.String(), "\n") + "\n"
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
