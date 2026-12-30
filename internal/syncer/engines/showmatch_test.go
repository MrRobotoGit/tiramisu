package engines

import "testing"

func TestFilesMatchShowLeadingGroupTag(t *testing.T) {
	known := []string{"Black Clover", "ブラッククローバー"}
	cases := []struct {
		name    string
		files   []string
		matched bool
	}{
		{"group in brackets", []string{"[Feibanyama] Black Clover S02E11 [IQIYI WebRip 2160p H265 Veryslow AAC Multi-Subs].mkv"}, true},
		{"group with dashes", []string{"[Doomdos] - Black Clover - S02E11 [2160p IQ WEB-DL].mkv"}, true},
		{"erai-raws", []string{"[Erai-raws] Black Clover - 11 [1080p][Multiple Subtitle].mkv"}, true},
		{"sugoi scene", []string{"black.clover.s02e11.1080p.web.h264-sugoi.mkv"}, true},
		{"plain title", []string{"Black Clover S02E11 Partner 1080p CR WEB-DL AAC2.0 H.264-VARYG.mkv"}, true},
		{"bare episode file", []string{"S02E11.mkv"}, true},
		{"wrong show stays rejected", []string{"[Feibanyama] Another Show S02E11 [1080p].mkv"}, false},
		{"bracketed wrong show stays rejected", []string{"[Another Show] S02E11.mkv"}, false},
		{"wrong show scene stays rejected", []string{"Another.Show.S02E11.1080p.WEB.H264-GRP.mkv"}, false},
	}
	for _, c := range cases {
		got, _ := filesMatchShow(c.files, known)
		if got != c.matched {
			t.Errorf("%s: filesMatchShow(%q) = %v, want %v", c.name, c.files, got, c.matched)
		}
	}
}

func TestFilesMatchShowEpisodeTitles(t *testing.T) {
	known := []string{"Hakata Tonkotsu Ramens", "博多豚骨ラーメンズ"}
	cases := []struct {
		name    string
		files   []string
		matched bool
	}{
		{"episode title only", []string{"Episode 01 - Play Ball.mkv", "Episode 02 - Irregular.mkv"}, true},
		{"single episode title", []string{"Episode 05 - Tryouts.mkv"}, true},
		{"ep number with letters", []string{"Ep. 03 - Something.mkv"}, true},
		{"erai-raws pack", []string{"[Erai-raws] Hakata Tonkotsu Ramens - 01 [1080p][Multiple Subtitle].mkv", "[Erai-raws] Hakata Tonkotsu Ramens - 12 END [1080p][Multiple Subtitle].mkv"}, true},
	}
	for _, c := range cases {
		got, _ := filesMatchShow(c.files, known)
		if got != c.matched {
			t.Errorf("%s: filesMatchShow(%q) = %v, want %v", c.name, c.files, got, c.matched)
		}
	}
}

func TestFilesMatchShowBracketedTitle(t *testing.T) {
	known := []string{"Oshi no Ko"}
	got, _ := filesMatchShow([]string{"[Oshi no Ko] - 05 [1080p].mkv"}, known)
	if !got {
		t.Error("bracketed title should match the show")
	}
}

func TestShowPrefixFromFilename(t *testing.T) {
	if got := showPrefixFromFilename("[Feibanyama] Black Clover S02E11 [2160p].mkv"); got != "black clover" {
		t.Errorf("bracket group: got %q, want %q", got, "black clover")
	}
	if got := showPrefixFromFilename("(Group) Black.Clover.S02E11.mkv"); got != "black clover" {
		t.Errorf("paren group: got %q, want %q", got, "black clover")
	}
	if got := showPrefixFromFilename("Episode 05 - Tryouts.mkv"); got != "" {
		t.Errorf("episode title only: got %q, want %q", got, "")
	}
	if got := showPrefixFromFilename("Ep. 03 - Something.mkv"); got != "" {
		t.Errorf("ep. title only: got %q, want %q", got, "")
	}
}
