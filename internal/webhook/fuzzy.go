package webhook

import (
	"strconv"
	"strings"
)

// FuzzyLevel scores how well a lowercase file name matches lowercase webhook titles:
// 3 full title, 2 series title, 1 series first word or title first word plus year, 0 none.
func FuzzyLevel(filename, title, series string, year int) int {
	if title != "" && (strings.Contains(filename, strings.ReplaceAll(title, " ", ".")) ||
		strings.Contains(filename, strings.ReplaceAll(title, " ", "_"))) {
		return 3
	}
	if series != "" {
		if strings.Contains(filename, strings.ReplaceAll(series, " ", ".")) ||
			strings.Contains(filename, strings.ReplaceAll(series, " ", "_")) {
			return 2
		}
		words := strings.Fields(series)
		if len(words) > 0 && len(words[0]) > 4 {
			cleanWord := strings.TrimRight(words[0], ":.,;!?")
			if len(cleanWord) > 4 && strings.Contains(filename, cleanWord) {
				return 1
			}
		}
	}
	if words := strings.Fields(title); len(words) > 0 {
		if len(words[0]) > 3 && strings.Contains(filename, words[0]) &&
			year > 0 && strings.Contains(filename, strconv.Itoa(year)) {
			return 1
		}
	}
	return 0
}
