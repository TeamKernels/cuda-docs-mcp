package index

import (
	"regexp"
	"strings"
	"unicode"
)

var (
	identTokRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:(?:\.|::)[A-Za-z_][A-Za-z0-9_]*)*`)
	fenceRe    = regexp.MustCompile("(?s)```[^\n]*\n(.*?)```")
	inlineRe   = regexp.MustCompile("`([^`\n]+)`")
	linkMdRe   = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
)

// StripLinks reduces [text](target) to text (the form indexed by FTS and scanned by grep).
func StripLinks(md string) string { return linkMdRe.ReplaceAllString(md, "$1") }

// splitIdent splits camelCase and underscore/dot/colon separated identifiers into words.
func splitIdent(id string) []string {
	var words []string
	var cur []rune
	rs := []rune(id)
	flush := func() {
		if len(cur) > 0 {
			words = append(words, string(cur))
			cur = cur[:0]
		}
	}
	for i, r := range rs {
		if r == '_' || r == '.' || r == ':' {
			flush()
			continue
		}
		if len(cur) > 0 {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return words
}

// IdentForms returns the three §8.2 forms of an identifier as FTS text.
func IdentForms(id string) (asIs, joined, split string) {
	asIs = id
	joined = strings.NewReplacer("::", "_", ".", "_").Replace(id)
	split = strings.Join(splitIdent(id), " ")
	return
}

// Idents builds the idents column for a node (§8.2).
func Idents(title, sig, md string) string {
	var src []string
	src = append(src, title, sig)
	for _, m := range fenceRe.FindAllStringSubmatch(md, -1) {
		src = append(src, m[1])
	}
	for _, m := range inlineRe.FindAllStringSubmatch(md, -1) {
		src = append(src, m[1])
	}
	seen := map[string]bool{}
	var sb strings.Builder
	n := 0
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			sb.WriteString(s)
			sb.WriteByte(' ')
		}
	}
	for _, s := range src {
		for _, id := range identTokRe.FindAllString(s, -1) {
			if len(id) > 80 || len(id) < 2 || seen["\x00"+id] {
				continue
			}
			seen["\x00"+id] = true
			if n++; n > 3000 {
				return sb.String()
			}
			a, j, sp := IdentForms(id)
			add(a)
			add(j)
			add(sp)
			add(strings.ToLower(a))
		}
	}
	return sb.String()
}
