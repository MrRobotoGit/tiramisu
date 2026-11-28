package webui

import (
	_ "embed"
	"fmt"
	"html/template"
	"strings"
)

//go:embed rail.html
var railSrc string

var railTmpl = template.Must(template.New("rail").Parse(railSrc))

// Markers a page puts where the shared navigation goes.
const (
	RailMark = "<!--tiramisu:rail-->"
	MenuMark = "<!--tiramisu:menu-btn-->"
)

const menuBtn = `<button type="button" class="btn sm menu-btn" onclick="TiramisuUI.toggleRail(true)" aria-label="Open navigation">≡</button>`

type railSection struct {
	ID, Num, Name string
	Dirty         bool // the Control Panel marks unsaved edits on it
}

var railSections = []railSection{
	{"streaming", "01", "Streaming & FUSE", true},
	{"network", "02", "Network & VPN", true},
	{"sources", "03", "Sources & Media", true},
	{"engine", "04", "Tentacle", true},
	{"release", "05", "Release Selection", true},
	{"scheduler", "06", "Scheduler", true},
	{"access", "07", "Access", false},
	{"history", "08", "History", true},
	{"friends", "09", "Friends", true},
}

// WithRail fills a page's markers with the shared rail and menu button; active is
// "dashboard", "library", "api" or "control". It panics on a page without exactly one of each.
func WithRail(page, active string) string {
	for _, m := range []string{RailMark, MenuMark} {
		if n := strings.Count(page, m); n != 1 {
			panic(fmt.Sprintf("webui: page %q has %d %s markers, want 1", active, n, m))
		}
	}
	var b strings.Builder
	err := railTmpl.Execute(&b, struct {
		Active   string
		Settings bool
		Sections []railSection
	}{active, active == "control", railSections})
	if err != nil {
		panic(err)
	}
	page = strings.Replace(page, RailMark, b.String(), 1)
	return strings.Replace(page, MenuMark, menuBtn, 1)
}
