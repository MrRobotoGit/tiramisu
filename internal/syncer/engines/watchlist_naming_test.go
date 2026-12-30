package engines

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanFilenamePreservesUnicodeAndTruncatesSafely(t *testing.T) {
	if got := cleanFilename("Amélie_2001"); got != "Amélie_2001" {
		t.Fatalf("cleanFilename(accented) = %q", got)
	}
	long := strings.Repeat("千", 50)
	got := cleanFilename(long)
	if len(got) > 90 {
		t.Fatalf("cleanFilename length = %d, want <= 90", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("cleanFilename produced invalid UTF-8: %q", got)
	}
	if got != strings.Repeat("千", 30) {
		t.Fatalf("cleanFilename did not cut on a rune boundary: %q", got)
	}
}
