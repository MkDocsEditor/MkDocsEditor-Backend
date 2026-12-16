package wiki

import "testing"

func TestNormalizeLineEndings(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"no line break", "no line break"},
		{"a\nb\n", "a\nb\n"},
		{"a\r\nb\r\nc", "a\nb\nc"},
		{"a\rb\rc\r", "a\nb\nc\n"},
		{"mixed\r\nlone\rlf\n", "mixed\nlone\nlf\n"},
		// a CR before CRLF is a line break of its own
		{"a\r\r\nb", "a\n\nb"},
		{"\r\n\r\n", "\n\n"},
		{"äöü 😀\r\n", "äöü 😀\n"},
	} {
		if got := NormalizeLineEndings(c.in); got != c.want {
			t.Errorf("NormalizeLineEndings(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
