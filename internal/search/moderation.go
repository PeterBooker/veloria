package search

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
)

// urlPattern matches common URL patterns in search terms.
var urlPattern = regexp.MustCompile(`(?i)(https?://|www\.|[a-z0-9-]+\.(com|net|org|io|co|info|biz|xyz|ru|cn|tk|ml|ga|cf|gq|top|work|click|link|site|online|store|shop|dev|app)\b)`)

// blockedWords is a fixed list of slurs, insults, and offensive terms that
// should force a search to be private so they don't appear on public listings.
// This is intentionally a curated list of unambiguous slurs — words that have
// no legitimate use in a code-search context.
// If this is not enough use LDNOOBW (List of Dirty, Naughty, Obscene, and Otherwise Bad Words).
var blockedWords = []string{
	"nigger",
	"nigga",
	"faggot",
	"fag",
	"retard",
	"retarded",
	"tranny",
	"kike",
	"spic",
	"wetback",
	"chink",
	"gook",
	"coon",
	"darkie",
	"beaner",
	"towelhead",
	"raghead",
	"whore",
	"slut",
	"cunt",
	"porn",
	"pornhub",
	"xvideos",
	"xhamster",
	"hentai",
	"onlyfans",
	"casino",
	"viagra",
	"cialis",
	"buy cheap",
	"free money",
}

// Limits on the text derived from a regex, so a pattern full of alternations
// or nested repeats cannot make moderation slow.
const (
	maxRegexTexts    = 64
	maxRegexTextLen  = 512
	maxRegexRepeats  = 3
	maxExpandedClass = 4
)

// shouldForcePrivate returns true if the search term contains a URL or
// blocked word, meaning it should not appear in public search listings.
// The term is a regex, so the text it spells out is checked as well as the
// raw source: otherwise spam-site\.ru or v[i]agra would stay public.
func shouldForcePrivate(term string) bool {
	if containsModeratedText(term) {
		return true
	}

	re, err := syntax.Parse(term, syntax.Perl)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(regexTexts(re), containsModeratedText)
}

func containsModeratedText(text string) bool {
	if urlPattern.MatchString(text) {
		return true
	}

	lower := strings.ToLower(text)
	for _, word := range blockedWords {
		if strings.Contains(lower, word) {
			return true
		}
	}

	return false
}

// regexTexts returns a bounded set of strings the regex matches, taking every
// branch of an alternation and small class, with and without optional parts.
func regexTexts(re *syntax.Regexp) []string {
	switch re.Op {
	case syntax.OpLiteral:
		return []string{string(re.Rune)}
	case syntax.OpCharClass:
		return classTexts(re.Rune)
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return []string{"."}
	case syntax.OpCapture, syntax.OpPlus:
		return regexTexts(re.Sub[0])
	case syntax.OpStar, syntax.OpQuest:
		return concatTexts([]string{""}, append([]string{""}, regexTexts(re.Sub[0])...))
	case syntax.OpRepeat:
		sub := regexTexts(re.Sub[0])
		texts := sub
		for range min(re.Min, maxRegexRepeats) - 1 {
			texts = concatTexts(texts, sub)
		}
		if re.Min == 0 {
			texts = concatTexts([]string{""}, append([]string{""}, texts...))
		}
		return texts
	case syntax.OpConcat:
		texts := []string{""}
		for _, sub := range re.Sub {
			texts = concatTexts(texts, regexTexts(sub))
		}
		return texts
	case syntax.OpAlternate:
		var texts []string
		for _, sub := range re.Sub {
			texts = append(texts, regexTexts(sub)...)
		}
		return concatTexts([]string{""}, texts)
	default:
		return []string{""}
	}
}

// classTexts expands a small class such as [i] or [Vv] in full. A large class
// stands for a space or a dot when it can match one, since those are what
// separate the words and domain labels being moderated.
func classTexts(ranges []rune) []string {
	var size rune
	for i := 0; i+1 < len(ranges); i += 2 {
		size += ranges[i+1] - ranges[i] + 1
	}
	if size <= maxExpandedClass {
		var texts []string
		for i := 0; i+1 < len(ranges); i += 2 {
			for r := ranges[i]; r <= ranges[i+1]; r++ {
				texts = append(texts, string(r))
			}
		}
		return texts
	}

	var texts []string
	for _, r := range []rune{' ', '.'} {
		if classContains(ranges, r) {
			texts = append(texts, string(r))
		}
	}
	if len(texts) == 0 {
		texts = append(texts, string(ranges[0]))
	}
	return texts
}

func classContains(ranges []rune, r rune) bool {
	for i := 0; i+1 < len(ranges); i += 2 {
		if ranges[i] <= r && r <= ranges[i+1] {
			return true
		}
	}
	return false
}

// concatTexts joins every prefix with every suffix, dropping duplicates and
// keeping within the text count and length limits.
func concatTexts(prefixes, suffixes []string) []string {
	texts := make([]string, 0, min(len(prefixes)*len(suffixes), maxRegexTexts))
	seen := make(map[string]struct{}, cap(texts))
	for _, p := range prefixes {
		for _, s := range suffixes {
			t := p + s
			if len(t) > maxRegexTextLen {
				t = t[:maxRegexTextLen]
			}
			if _, ok := seen[t]; ok {
				continue
			}
			seen[t] = struct{}{}
			texts = append(texts, t)
			if len(texts) == maxRegexTexts {
				return texts
			}
		}
	}
	return texts
}
