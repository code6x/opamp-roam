// Package text makes text from outside safe to show.
package text

import (
	"strings"
	"unicode"
)

// Clean makes one line of printable text with at most max characters. Text of an agent or of a
// program may hold control characters, or marks that turn the direction of the line.
func Clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s, " "))
	return Cut(strings.Join(strings.Fields(s), " "), max)
}

// Cut shortens a text to max characters. The last one is then "…".
func Cut(s string, max int) string {
	count, end := 0, 0
	for i := range s {
		if count == max {
			return s[:end] + "…"
		}
		if count++; count == max {
			end = i
		}
	}
	return s
}

// Short is the start of a commit or a hash.
func Short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
