package daemon

import "testing"

// uesc builds the literal escape text for a rune, e.g. uesc("202e") is a
// backslash followed by "u202e".
func uesc(hex string) string { return `\` + "u" + hex }

func TestQuoteArg(t *testing.T) {
	rlo := string(rune(0x202e)) // right-to-left override
	for in, want := range map[string]string{
		"":                 "''",
		"ls":               "ls",
		"/a/b.c=d,e@f":     "/a/b.c=d,e@f",
		"two words":        "'two words'",
		"it's":             `'it'\''s'`,
		"a\nb":             `$'a\x0ab'`,
		"\x1b[2Jclear":     `$'\x1b[2Jclear'`,
		"x" + rlo + "evil": `$'x` + uesc("202e") + `evil'`,
		"bad\xffbyte":      `$'bad\xffbyte'`,
		"q'\x00":           `$'q\'\x00'`,
		"back\\slash\t":    `$'back\\slash\x09'`,
	} {
		if got := quoteArg(in); got != want {
			t.Errorf("quoteArg(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestSanitize(t *testing.T) {
	for in, want := range map[string]string{
		"plain text":                       "plain text",
		"ünïcödé":                          "ünïcödé",
		"a\x1b]0;x\x07":                    `a\x1b]0;x\x07`,
		"rtl" + string(rune(0x2066)) + "x": "rtl" + uesc("2066") + "x",
		"nbsp" + string(rune(0xa0)):        "nbsp" + uesc("00a0"),
		"c1" + string(rune(0x9b)):          "c1" + uesc("009b"),
	} {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %s, want %s", in, got, want)
		}
	}
}
