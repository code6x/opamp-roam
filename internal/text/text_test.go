package text

import "testing"

func TestClean(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"plain", "plain"},
		{"two\nlines\tand\x1b[31m color", "two lines and [31m color"},
		{"left\u202eright\u200b.", "left right ."},
		{"bad\xffbyte", "bad byte"},
		{"  много   думи ", "много думи"},
	} {
		if got := Clean(tt.in, 100); got != tt.want {
			t.Errorf("Clean(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestCutCountsCharacters(t *testing.T) {
	if got := Cut("абвгд", 4); got != "абв…" {
		t.Errorf("got %q", got)
	}
	if got := Cut("абвг", 4); got != "абвг" {
		t.Errorf("got %q", got)
	}
}
