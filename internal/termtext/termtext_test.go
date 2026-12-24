package termtext

import (
	"strings"
	"testing"
	"unicode"
)

func TestLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                             "",
		"sites/abc/files/größe 1.html": "sites/abc/files/größe 1.html",
		`C:\Temp\"a"`:                  `C:\Temp\"a"`,
		"\x1b[2J\x1b]52;c;QQ==\x07":    `\x1b[2J\x1b]52;c;QQ==\a`,
		"a\nb\r\tc":                    `a\nb\r\tc`,
		"\u009b31m":                    `\u009b31m`, // CSI in one character
		"a\u202egnp.exe":               `a\u202egnp.exe`,
		"\u2028\u200b\ufeff":           `\u2028\u200b\ufeff`,
		"\xff\xfe\xc3":                 `\xff\xfe\xc3`,
		"\ufffd":                       "\ufffd", // a real one is a character
		"日本 👍":                         "日本 👍",
	} {
		if got := Line(in); got != want {
			t.Errorf("Line(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestLinesIndentsWhatItDoesNotKnow(t *testing.T) {
	in := "first\r\nsecond\n2026-01-02  target=x\x1b[1A\rover\ttab"
	want := "first\n    second\n    2026-01-02  target=x\\x1b[1A\\rover    tab"
	if got := Lines(in, "    "); got != want {
		t.Errorf("Lines = %q, want %q", got, want)
	}
}

func TestShort(t *testing.T) {
	if got := Short("äöü\n", 4); got != `äöü\n` {
		t.Errorf("Short cut what fits: %q", got)
	}
	if got := Short("äöüß", 3); got != "äöü…" {
		t.Errorf("Short = %q", got)
	}
}

// Nothing a terminal acts on is left, whatever the bytes are.
func TestNothingButVisibleCharactersIsLeft(t *testing.T) {
	var all strings.Builder
	for b := range 256 {
		all.WriteByte(byte(b))
	}
	for r := rune(0x80); r < 0x3000; r++ {
		all.WriteRune(r)
	}
	for _, got := range []string{Line(all.String()), Short(all.String(), 1<<20), strings.ReplaceAll(Lines(all.String(), ""), "\n", "")} {
		for _, r := range got {
			if !unicode.IsPrint(r) {
				t.Fatalf("%U is left", r)
			}
		}
	}
}
