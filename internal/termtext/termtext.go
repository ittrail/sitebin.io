// Package termtext makes text of somebody else's safe to print on a terminal:
// an abuse report, the name of a file an app wrote, what another server
// answered. A terminal acts on what it is sent. Text that holds an escape
// sequence could clear the screen, rewrite the lines above it or set the
// clipboard, and one that holds a line break could pass for a line of the
// command's own.
//
// Whatever is no visible character is shown as Go would write it (\x1b,
// \u202e), so nothing is hidden from the reader either.
package termtext

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Line is s on one line: line breaks and tabs are written out too.
func Line(s string) string { return shown(s, nil) }

// Lines is s with its line breaks, each further line behind indent. A command
// that indents what it did not write itself has no line of its own that starts
// like that.
func Lines(s, indent string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return shown(s, func(r rune) (string, bool) {
		switch r {
		case '\n':
			return "\n" + indent, true
		case '\t':
			return "    ", true
		}
		return "", false
	})
}

// Short is Line, cut after max characters: a path can be as long as a page.
func Short(s string, max int) string {
	n := 0
	for i := range s {
		if n == max {
			return Line(s[:i]) + "…"
		}
		n++
	}
	return Line(s)
}

// shown writes out what is no visible character of s, unless as has another
// text for it.
func shown(s string, as func(rune) (string, bool)) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		part := s[i : i+n]
		i += n
		if as != nil {
			if t, ok := as(r); ok {
				b.WriteString(t)
				continue
			}
		}
		if r == utf8.RuneError && n == 1 || !unicode.IsPrint(r) {
			q := strconv.QuoteToASCII(part)
			part = q[1 : len(q)-1]
		}
		b.WriteString(part)
	}
	return b.String()
}
