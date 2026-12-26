package library

import "testing"

func TestParseSeasonEpisodeAnimeNames(t *testing.T) {
	cases := []struct {
		name        string
		season, ep  int
	}{
		{"Black_Clover_S02E10_48877770.mkv", 2, 10},
		{"Show 1x05.mkv", 1, 5},
		{"[Erai-raws] Hakata Tonkotsu Ramens - 01 [1080p][Multiple Subtitle].mkv", 0, 1},
		{"[Erai-raws] Hakata Tonkotsu Ramens - 12 END [1080p][Multiple Subtitle].mkv", 0, 12},
		{"Episode 05 - Tryouts.mkv", 0, 5},
		{"Ep. 03 - Something.mkv", 0, 3},
		{"No episode here.mkv", 0, 0},
		{"Show 2018 [1080p].mkv", 0, 0},
	}
	for _, c := range cases {
		s, e := ParseSeasonEpisode(c.name)
		if s != c.season || e != c.ep {
			t.Errorf("%s: got (%d,%d), want (%d,%d)", c.name, s, e, c.season, c.ep)
		}
	}
}
