package library

import (
	"strings"
	"testing"
	"unicode/utf8"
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

func TestSanitizeMovieNameCapsLongTitlesOnRuneBoundary(t *testing.T) {
	if got := SanitizeMovieName(strings.Repeat("A", 150)); got != strings.Repeat("A", 150) {
		t.Fatalf("ordinary ASCII title changed length: %d", len(got))
	}
	long := strings.Repeat("千", 100)
	got := SanitizeMovieName(long)
	if len(got) > maxMovieTitleBytes {
		t.Fatalf("sanitized title is %d bytes, limit %d", len(got), maxMovieTitleBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("sanitized title is not valid UTF-8")
	}
	if got != strings.Repeat("千", 60) {
		t.Fatalf("CJK title was not capped on a rune boundary: %d runes", utf8.RuneCountInString(got))
	}
}

func TestBuildMovieFilenameStaysWithinFilesystemLimit(t *testing.T) {
	name := BuildMovieFilename(MovieName{
		Title:        strings.Repeat("千", 100),
		ReleaseDate:  "2026-01-01",
		ReleaseTitle: "Movie.2026.2160p.HDR.Atmos.REMUX",
		Is4K:         true,
		Hash:         strings.Repeat("a", 40),
	})
	if len(name)+len(".1234567890.tmp") > 255 {
		t.Fatalf("stub filename too long with temp suffix: %d bytes", len(name))
	}
	if !utf8.ValidString(name) {
		t.Fatal("stub filename is not valid UTF-8")
	}
}

func TestParseSeasonEpisodeLeavesAnimeNames(t *testing.T) {
	cases := []struct {
		name       string
		season, ep int
	}{
		{"Black_Clover_S02E10_48877770.mkv", 2, 10},
		{"Show 1x05.mkv", 1, 5},
		{"Show.S00E01.Special.mkv", 0, 1},
		{"Mr.Robot.0x07.mkv", 0, 7},
		{"[Erai-raws] Hakata Tonkotsu Ramens - 01 [1080p][Multiple Subtitle].mkv", 0, 0},
		{"Episode 05 - Tryouts.mkv", 0, 0},
		{"[G] Show - 05 [1920x1080].mkv", 0, 0},
		{"Mr.Robot.AAC2.0x264.mkv", 0, 0},
	}
	for _, c := range cases {
		s, e := ParseSeasonEpisode(c.name)
		if s != c.season || e != c.ep {
			t.Errorf("%s: got (%d,%d), want (%d,%d)", c.name, s, e, c.season, c.ep)
		}
	}
}

func TestParseManualEpisode(t *testing.T) {
	cases := []struct {
		name       string
		hint       int
		counts     map[int]int
		season, ep int
	}{
		{"Black_Clover_S02E10_48877770.mkv", 1, nil, 2, 10},
		{"Show 1x05.mkv", 1, nil, 1, 5},
		{"[Erai-raws] Hakata Tonkotsu Ramens - 01 [1080p][Multiple Subtitle].mkv", 1, nil, 1, 1},
		{"[Erai-raws] Hakata Tonkotsu Ramens - 12 END [1080p][Multiple Subtitle].mkv", 1, nil, 1, 12},
		{"Episode 05 - Tryouts.mkv", 1, nil, 1, 5},
		{"Ep. 03 - Something.mkv", 1, nil, 1, 3},
		{"No episode here.mkv", 1, nil, 0, 0},
		{"Show 2018 [1080p].mkv", 1, nil, 0, 0},
		{"Show - 01v2 (1080p).mkv", 1, nil, 1, 1},
		{"Show_-_01_[1080p].mkv", 1, nil, 1, 1},
		{"[Oshi no Ko] - 05 [1080p].mkv", 1, nil, 1, 5},
		{"[G] Show - 05 [1920x1080].mkv", 1, nil, 1, 5},
		// Refused rather than guessed.
		{"Show - 12.5 [1080p].mkv", 1, nil, 0, 0},
		{"Episode 05.5 - Half.mkv", 1, nil, 0, 0},
		{"Show - OVA - 01 [1080p].mkv", 1, nil, 0, 0},
		{"Show - Special - 02 [1080p].mkv", 1, nil, 0, 0},
		{"Show - NCOP - 01 [1080p].mkv", 1, nil, 0, 0},
		{"Show - NCED - 02 [1080p].mkv", 1, nil, 0, 0},
		{"Specials/Show - 01.mkv", 1, nil, 0, 0},
		{"Show.S00E02.mkv", 1, nil, 0, 2},
		{"Mr.Robot.0x07.mkv", 1, nil, 0, 7},
		{"Show 105 - 24 Hours Later.mkv", 1, nil, 0, 0},
		{"Show - 05 - The Title.mkv", 1, nil, 1, 5},
		{"Show - 05 - 24 Hours Later.mkv", 1, nil, 1, 5},
		{"Mob Psycho 100 - 05.mkv", 1, nil, 1, 5},
		{"Show - Trailer - 05 [1080p].mkv", 1, nil, 0, 0},
		{"Show - Extras - 05 [1080p].mkv", 1, nil, 0, 0},
		{"Show Interview - 05 [1080p].mkv", 1, nil, 0, 0},
		{"Show Sample - 05 [1080p].mkv", 1, nil, 0, 0},
		{"Show - 1080p.mkv", 1, nil, 0, 0},
		{"The Daily Show - 2026-12-15.mkv", 1, nil, 0, 0},
		{"Trailer Park Boys - Pilot.mkv", 1, nil, 0, 0},
		{"Extras.105.mkv", 1, nil, 0, 0},
		{"Show - 25 [1080p].mkv", 2, map[int]int{2: 12}, 0, 0},
		{"Show - 20 [1080p].mkv", 2, map[int]int{2: 24}, 2, 20},
		// Season-less numbers are refused when their season is not the requested one.
		{"Show S01/Show - 05.mkv", 2, nil, 0, 0},
		{"Show S01/Show - 05.mkv", 1, nil, 1, 5},
		{"Show Season 1/Show - 05.mkv", 1, nil, 1, 5},
		{"Show S2 - 05 [1080p].mkv", 2, nil, 2, 5},
		{"Show S2 - 05 [1080p].mkv", 1, nil, 0, 0},
		{"Season 2/Show - 05.mkv", 2, nil, 2, 5},
		{"Season 2/Show - 05.mkv", 1, nil, 0, 0},
		// Ordinary titles that happen to name extras are still episodes when SxxEyy is explicit.
		{"Trailer.Park.Boys.S01E05.1080p.mkv", 1, nil, 1, 5},
		{"Extras.S01E01.1080p.mkv", 1, nil, 1, 1},
		{"Interview.with.the.Vampire.S01E02.1080p.mkv", 1, nil, 1, 2},
		{"Sheriff.Country.S01E06.Exit.Interview.2160p.mkv", 1, nil, 1, 6},
		{"Extras/S01/Extras.S01E02.mkv", 1, nil, 1, 2},
		{"Extras/S01/Show.S01E02.mkv", 1, nil, 0, 0},
		{"Interview with the Vampire (2022)/S01/Interview.with.the.Vampire.S01E05.mkv", 1, nil, 1, 5},
		{"Show/Extras/Show.S01E05.mkv", 1, nil, 0, 0},
		{"Sample/S01/Sample.S01E01.mkv", 1, nil, 1, 1},
		{"Show.S01E05.Sample.mkv", 1, nil, 0, 0},
		{"Sample/Show.S01E05.mkv", 1, nil, 0, 0},
		{"Show.Sample.S01E05.1080p.mkv", 1, nil, 1, 5},
		// Explicit SxxEyy ignores the TMDB count; only season-less numbers are capped.
		{"Show.S01E13.1080p.mkv", 1, map[int]int{1: 12}, 1, 13},
		{"Mr.Robot.S00E01.Special.mkv", 1, nil, 0, 1},
		{"Mr.Robot.AAC2.0x264.mkv", 1, nil, 0, 0},
		// Double episodes: ParseManualEpisode reports the first; picking matches either.
		{"Show.S01E05E06.1080p.mkv", 1, nil, 1, 5},
		{"Show.S01E05-E06.1080p.mkv", 1, nil, 1, 5},
		// Extras and season folders for anime names.
		{"Extras/Episode 5 - Behind the Scenes.mkv", 1, nil, 0, 0},
		{"Season 1/Show - 05 - Bloopers.mkv", 1, nil, 0, 0},
	}
	for _, c := range cases {
		s, e := ParseManualEpisode(c.name, c.hint, c.counts)
		if s != c.season || e != c.ep {
			t.Errorf("%s: got (%d,%d), want (%d,%d)", c.name, s, e, c.season, c.ep)
		}
	}
}

func TestParseManualEpisodesDouble(t *testing.T) {
	for _, name := range []string{"Show.S01E05E06.1080p.mkv", "Show.S01E05-E06.1080p.mkv"} {
		season, eps, _, _, ok := parseManualEpisodes(name, 1, nil)
		if !ok || season != 1 || len(eps) != 2 || eps[0] != 5 || eps[1] != 6 {
			t.Errorf("%s: got season %d episodes %v ok %v, want 1 [5 6] true", name, season, eps, ok)
		}
	}
	if _, eps, _, _, ok := parseManualEpisodes("Show.S01E05-1080p.mkv", 1, nil); !ok || len(eps) != 1 {
		t.Errorf("resolution after dash must not become an episode: got %v ok %v", eps, ok)
	}
	if _, eps, _, _, ok := parseManualEpisodes("Show.S01E05-13 Hours.mkv", 1, nil); !ok || len(eps) != 1 || eps[0] != 5 {
		t.Errorf("a title number without E must not expand the episode: got %v ok %v", eps, ok)
	}
	_, eps, _, _, ok := parseManualEpisodes("Show.S01E01-E04.1080p.mkv", 1, nil)
	if !ok || len(eps) != 4 || eps[0] != 1 || eps[3] != 4 {
		t.Errorf("range should cover 1..4: got %v ok %v", eps, ok)
	}
}

func TestPackEpisodeSeasonZeroNxN(t *testing.T) {
	if season, ep, ok := PackEpisode("Mr.Robot.0x07.mkv"); !ok || season != 0 || ep != 7 {
		t.Errorf("PackEpisode(0x07) = (%d,%d,%v), want (0,7,true)", season, ep, ok)
	}
	if season, ep, _, _, ok := parseManualEpisodes("Mr.Robot.0x07.mkv", 1, nil); !ok || season != 0 || ep[0] != 7 {
		t.Errorf("manual pack parse of 0x07 = (%d,%v,%v), want (0,[7],true)", season, ep, ok)
	}
	if _, _, ok := PackEpisode("Mr.Robot.AAC2.0x264.mkv"); ok {
		t.Error("AAC2.0x264 must not be read as an episode")
	}
}

func TestPickFileForEpisodeStrict(t *testing.T) {
	m := &Manager{}
	req := AddRequest{Season: 1, Episode: 5}
	picked, err := m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "Extras/Episode 5 - Behind the Scenes.mkv", Length: 900},
		{ID: 2, Path: "Show.S01E05.1080p.mkv", Length: 500},
		{ID: 3, Path: "Show - 05 [1080p].mkv", Length: 400},
	})
	if err != nil || picked.ID != 2 {
		t.Fatalf("exact match should win over extra and season-less: got %+v, err %v", picked, err)
	}

	req = AddRequest{Season: 2, Episode: 5}
	picked, err = m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "Season 1/Show - 05.mkv", Length: 1000},
		{ID: 2, Path: "Season 2/Show - 05.mkv", Length: 500},
	})
	if err != nil || picked.ID != 2 {
		t.Fatalf("Season 2 folder should be respected: got %+v, err %v", picked, err)
	}

	req = AddRequest{Season: 2, Episode: 5, SeasonEpisodeCounts: map[int]int{2: 12}}
	if _, err := m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "Show - 25.mkv", Length: 500},
	}); err == nil {
		t.Fatal("season-less number past the season count should be refused")
	}

	// A resolution in brackets is not a season/episode.
	req = AddRequest{Season: 1, Episode: 5}
	picked, err = m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "[G] Show - 05 [1920x1080].mkv", Length: 500},
	})
	if err != nil || picked.ID != 1 {
		t.Fatalf("resolution must not be read as S1920E1080: got %+v, err %v", picked, err)
	}

	// Double episodes match either number.
	for _, ep := range []int{5, 6} {
		req = AddRequest{Season: 1, Episode: ep}
		for _, name := range []string{"Show.S01E05E06.1080p.mkv", "Show.S01E05-E06.1080p.mkv"} {
			picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: name, Length: 500}})
			if err != nil || picked.ID != 1 {
				t.Fatalf("double episode %s should match E%02d: got %+v, err %v", name, ep, picked, err)
			}
		}
	}

	// An explicit episode passes even when TMDB's episode count is behind.
	req = AddRequest{Season: 1, Episode: 13, SeasonEpisodeCounts: map[int]int{1: 12}}
	picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: "Show.S01E13.1080p.mkv", Length: 500}})
	if err != nil || picked.ID != 1 {
		t.Fatalf("explicit S01E13 should be available even with count 12: got %+v, err %v", picked, err)
	}

	// Ordinary titles with extras words are episodes.
	req = AddRequest{Season: 1, Episode: 5}
	picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: "Trailer.Park.Boys.S01E05.1080p.mkv", Length: 500}})
	if err != nil || picked.ID != 1 {
		t.Fatalf("Trailer Park Boys should not be an extra: got %+v, err %v", picked, err)
	}
	req = AddRequest{Season: 1, Episode: 2}
	picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: "Extras/S01/Extras.S01E02.mkv", Length: 500}})
	if err != nil || picked.ID != 1 {
		t.Fatalf("Extras/S01/Extras.S01E02 is an episode: got %+v, err %v", picked, err)
	}

	// A special is skipped and the codec-looking file falls back as an unnamed file.
	req = AddRequest{Season: 1, Episode: 5}
	picked, err = m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "Mr.Robot.S00E01.Special.mkv", Length: 900},
		{ID: 2, Path: "Mr.Robot.AAC2.0x264.mkv", Length: 500},
	})
	if err != nil || picked.ID != 2 {
		t.Fatalf("AAC2.0x264 must not count as an episode or block fallback: got %+v, err %v", picked, err)
	}

	// Formats that name no episode still fall back to the only/largest video.
	for _, name := range []string{
		"Show - 1080p.mkv",
		"The Daily Show - 2026-12-15.mkv",
		"Trailer Park Boys - Pilot.mkv",
		"Extras.105.mkv",
	} {
		req = AddRequest{Season: 1, Episode: 5}
		picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: name, Length: 500}})
		if err != nil || picked.ID != 1 {
			t.Fatalf("%s should fall back to the video: got %+v, err %v", name, picked, err)
		}
	}

	// Anime dash title format is read directly.
	req = AddRequest{Season: 1, Episode: 5}
	picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: "Show - 05 - The Title.mkv", Length: 500}})
	if err != nil || picked.ID != 1 {
		t.Fatalf("Show - 05 - The Title should match E05: got %+v, err %v", picked, err)
	}

	// Asking for an episode inside a range matches the file.
	req = AddRequest{Season: 1, Episode: 3}
	picked, err = m.pickFileForEpisode(req, []FileStat{{ID: 1, Path: "Show.S01E01-E04.1080p.mkv", Length: 500}})
	if err != nil || picked.ID != 1 {
		t.Fatalf("E03 should match S01E01-E04: got %+v, err %v", picked, err)
	}

	// A single-episode file beats a range covering the same episode.
	req = AddRequest{Season: 1, Episode: 3}
	picked, err = m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "Show.S01E01-E04.1080p.mkv", Length: 1000},
		{ID: 2, Path: "Show.S01E03.1080p.mkv", Length: 500},
	})
	if err != nil || picked.ID != 2 {
		t.Fatalf("single E03 should beat a larger range covering E03: got %+v, err %v", picked, err)
	}

	// A number in the title without its own E must not steal the next episode.
	req = AddRequest{Season: 1, Episode: 6}
	picked, err = m.pickFileForEpisode(req, []FileStat{
		{ID: 1, Path: "Show S01E05-13 Hours.mkv", Length: 1000},
		{ID: 2, Path: "Show S01E06.mkv", Length: 500},
	})
	if err != nil || picked.ID != 2 {
		t.Fatalf("E06 file should win over a larger S01E05 title-number file: got %+v, err %v", picked, err)
	}
}
