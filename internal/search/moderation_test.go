package search

import (
	"regexp/syntax"
	"testing"
)

func TestShouldForcePrivate(t *testing.T) {
	tests := []struct {
		name string
		term string
		want bool
	}{
		// Normal search terms — should remain public.
		{"normal term", "add_action", false},
		{"normal with spaces", "wp_query meta_key", false},
		{"regex pattern", `\.php$`, false},
		{"code pattern", "eval(base64_decode", false},
		{"minified filter", `\.min\.(js|css)$`, false},
		{"regex alternation", `\$wpdb->(query|get_results)\s*\(`, false},
		{"regex classes", `function\s+\w+\(`, false},
		{"regex many choices", `add_(action|filter)\s*\(\s*['"](init|wp_head|admin_init)['"]`, false},

		// URLs — should be forced private.
		{"http url", "https://example.com/scam", true},
		{"http no s", "http://spam.net", true},
		{"www prefix", "www.buycheapstuff.com", true},
		{"bare domain .com", "visit example.com today", true},
		{"bare domain .net", "check spam.net now", true},
		{"bare domain .org", "go to evil.org", true},
		{"bare domain .io", "my-site.io", true},
		{"bare domain .xyz", "cheap.xyz", true},
		{"bare domain .ru", "malware.ru", true},
		{"bare domain .shop", "deals.shop", true},

		// Blocked words — should be forced private.
		{"slur", "nigger", true},
		{"slur mixed case", "NIGGER", true},
		{"slur in phrase", "some nigga stuff", true},
		{"offensive word", "faggot", true},
		{"spam keyword", "buy cheap pills", true},
		{"porn site", "pornhub", true},
		{"casino spam", "casino bonus free", true},
		{"viagra spam", "viagra online", true},

		// URLs and blocked words written in regex syntax — should be forced private.
		{"regex escaped domain", `spam-site\.ru`, true},
		{"regex escaped www", `www\.spam-site\.ru`, true},
		{"regex optional scheme", `https?://spam-site\.ru`, true},
		{"regex class scheme", `http[s]://spam-site\.ru`, true},
		{"regex class dot", `spam-site[.]ru`, true},
		{"regex repeated www", `w{3}\.spam-site\.ru`, true},
		{"regex class word", `v[i]agra`, true},
		{"regex case class word", `[Vv]iagra`, true},
		{"regex group word", `c(a)sino`, true},
		{"regex later branch", `(foo|v[i]agra)`, true},
		{"regex optional letter", `viag?ra`, true},
		{"regex whitespace", `free\s+money`, true},
		{"regex text cap alternation", `[abcd]{3}|v[i]agra`, true},
		{"regex text cap prefix", `(?:[abcd]{3}|v)[i]agra`, true},
		{"regex text cap domain", `(?:[abcd]{3}|spam-site\.ru)`, true},
		{"regex text cap exceeded", `[abcd]{3}[efgh]{2}|foo`, true},
		{"regex text cap exceeded word", `(?:[abcd]{3}[efgh]{2}|v)[i]agra`, true},

		// Already private — function still returns true (caller handles dedup).
		{"url still flagged", "https://scam.com", true},

		// Edge cases.
		{"empty string", "", false},
		{"domain-like but not TLD", "example.notarealtld", false},
		{"partial word ok", "document", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldForcePrivate(tt.term); got != tt.want {
				t.Errorf("shouldForcePrivate(%q) = %v, want %v", tt.term, got, tt.want)
			}
		})
	}
}

func TestShouldForcePrivateBoundsRegexTexts(t *testing.T) {
	terms := []string{
		`(a|b|c|d)(e|f|g|h)(i|j|k|l)(m|n|o|p)(q|r|s|t)`,
		`((x{10}){10}){10}`,
		`(spam\.ru ){1000}`,
		`(a?b?c?d?e?f?g?h?i?j?k?l?){100}`,
	}
	for _, term := range terms {
		re, err := syntax.Parse(term, syntax.Perl)
		if err != nil {
			t.Fatalf("parse %q: %v", term, err)
		}
		texts, _ := regexTexts(re)
		if len(texts) > maxRegexTexts {
			t.Errorf("regexTexts(%q) returned %d texts, want at most %d", term, len(texts), maxRegexTexts)
		}
		for _, text := range texts {
			if len(text) > maxRegexTextLen {
				t.Errorf("regexTexts(%q) returned a %d byte text, want at most %d", term, len(text), maxRegexTextLen)
			}
		}
	}
}
