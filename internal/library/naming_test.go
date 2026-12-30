package library

import (
	"strings"
	"testing"
)

func TestSanitizeMovieNamePreservesUnicodeAndASCIIBehavior(t *testing.T) {
	cases := map[string]string{
		"Léon: The Professional":    "Léon_The_Professional",
		"Les Misérables":            "Les_Misérables",
		"Pokémon Detective Pikachu": "Pokémon_Detective_Pikachu",
		"Amélie":                    "Amélie",
		"Ame\u0301lie":              "Amélie",
		"Joker: Folie à Deux":       "Joker_Folie_à_Deux",
		"WALL·E":                    "WALL_E",
		"Schindler's List":          "Schindler_s_List",
		"千と千尋の神隠し":                  "千と千尋の神隠し",
		"Война и мир":               "Война_и_мир",
		"  A/B\\C:D  ":              "A_B_C_D",
		"The_Truman_Show":           "The_Truman_Show",
	}
	for input, want := range cases {
		if got := SanitizeMovieName(input); got != want {
			t.Errorf("SanitizeMovieName(%q) = %q, want %q", input, got, want)
		}
	}
	if got := SanitizeMovieName("Ame\u0301lie"); got != "Amélie" {
		t.Errorf("SanitizeMovieName(decomposed) = %q, want NFC Amélie", got)
	}
}

func TestLegacySanitizeMovieName(t *testing.T) {
	cases := map[string]string{
		"Les Misérables": "Les_Mis_rables",
		"Léon":           "L_on",
	}
	for input, want := range cases {
		if got := legacySanitizeMovieName(input); got != want {
			t.Errorf("legacySanitizeMovieName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBuildMovieFilenamePreservesAccents(t *testing.T) {
	hash := strings.Repeat("a", 40)
	name := BuildMovieFilename(MovieName{
		Title:        "Léon: The Professional",
		ReleaseDate:  "1994-09-14",
		ReleaseTitle: "Leon.1994.2160p.DV.Atmos",
		Is4K:         true,
		Hash:         hash,
	})
	want := "Léon_The_Professional_1994_2160p_DV_Atmos_aaaaaaaa.mkv"
	if name != want {
		t.Fatalf("BuildMovieFilename = %q, want %q", name, want)
	}
}
