package library

import "testing"

func TestParseSeasonEpisodeLeavesAnimeNames(t *testing.T) {
	cases := []struct {
		name       string
		season, ep int
	}{
		{"Black_Clover_S02E10_48877770.mkv", 2, 10},
		{"Show 1x05.mkv", 1, 5},
		{"[Erai-raws] Hakata Tonkotsu Ramens - 01 [1080p][Multiple Subtitle].mkv", 0, 0},
		{"Episode 05 - Tryouts.mkv", 0, 0},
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
		// Refused rather than guessed.
		{"Show - 12.5 [1080p].mkv", 1, nil, 0, 0},
		{"Episode 05.5 - Half.mkv", 1, nil, 0, 0},
		{"Show - OVA - 01 [1080p].mkv", 1, nil, 0, 0},
		{"Show - Special - 02 [1080p].mkv", 1, nil, 0, 0},
		{"Specials/Show - 01.mkv", 1, nil, 0, 0},
		// An explicit S00 is a special of season 0 (upstream PackEpisode semantics).
		{"Show.S00E02.mkv", 1, nil, 0, 2},
		{"Show 105 - 24 Hours Later.mkv", 1, nil, 0, 0},
		{"Show - 25 [1080p].mkv", 2, map[int]int{2: 12}, 0, 0},
		{"Show - 20 [1080p].mkv", 2, map[int]int{2: 24}, 2, 20},
		// Season folders and extras.
		{"Season 2/Show - 05.mkv", 1, nil, 2, 5},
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
		t.Fatal("number past the season count should be refused")
	}
}
