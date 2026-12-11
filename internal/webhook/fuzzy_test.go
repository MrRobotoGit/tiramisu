package webhook

import "testing"

func TestFuzzyLevel(t *testing.T) {
	cases := []struct {
		name, file, title, series string
		year                      int
		want                      int
	}{
		{"full title dots", "the.matrix.1999.mkv", "the matrix", "", 1999, 3},
		{"full title underscores", "the_matrix_1999.mkv", "the matrix", "", 0, 3},
		{"series dots", "breaking.bad.s01e01.mkv", "pilot", "breaking bad", 0, 2},
		{"series first word", "severance.s01e01.mkv", "good news about hell", "severance: the show", 0, 1},
		{"series first word too short", "lost.s01e01.mkv", "pilot", "lost world", 0, 0},
		{"first word and year", "dune.part.two.2024.mkv", "dune messiah", "", 2024, 1},
		{"first word without year", "dune.part.two.2024.mkv", "dune messiah", "", 0, 0},
		{"first word wrong year", "dune.part.two.2024.mkv", "dune messiah", "", 2021, 0},
		{"no match", "alien.1979.mkv", "the matrix", "", 1999, 0},
		{"empty", "alien.1979.mkv", "", "", 0, 0},
	}
	for _, c := range cases {
		if got := FuzzyLevel(c.file, c.title, c.series, c.year); got != c.want {
			t.Errorf("%s: FuzzyLevel = %d, want %d", c.name, got, c.want)
		}
	}
}
