package vetmanager

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	lineBreakTag = regexp.MustCompile(`(?i)<\s*(br\s*/?|/p|/div|/li|/tr|/h[1-6])\s*>`)
	anyTag       = regexp.MustCompile(`<[^>]*>`)
	spaces       = regexp.MustCompile(`[ \t\x{00a0}]+`)
	blankLines   = regexp.MustCompile(`\n{3,}`)
)

// CleanText turns the HTML VetManager keeps in medical notes into plain text:
// tags go, line breaks stay, entities are decoded, runs of blanks collapse.
func CleanText(s string) string {
	s = lineBreakTag.ReplaceAllString(s, "\n")
	s = anyTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r", "")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(spaces.ReplaceAllString(l, " "))
	}
	s = blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
	return strings.TrimSpace(s)
}

// Shorten cuts s to at most n runes, adding "…" when it was longer.
func Shorten(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRight(string(r[:n]), " \n") + "…"
}
