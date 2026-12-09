package parse

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

var (
	ptxRe    = regexp.MustCompile(`^(.*Instructions?):\s*(\S+)$`)
	fnHeadRe = regexp.MustCompile(`^[A-Za-z_][\w<>:]*\(\)$`)
	declRe   = regexp.MustCompile(`(?s)^(?:template\s*<[^>]*>\s*)?(?:[A-Za-z_][\w:<>,\*&]*[\s\*&]+)+([A-Za-z_]\w*)\s*\(.*\)\s*(?:const|noexcept|volatile|=\s*0|\s)*$`)
	cCommRe  = regexp.MustCompile(`(?s)/\*.*?\*/|//[^\n]*`)
)

var cKeywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`if for while switch return sizeof defined void int float double char short long unsigned signed bool struct class enum union typedef
		template typename namespace using auto const static inline extern else do case default new delete goto throw try catch asm volatile register`) {
		cKeywords[k] = true
	}
}

// declNames returns function names declared in a code block. strict requires every statement to be a declaration.
func declNames(text string, strict bool) []string {
	if strings.Count(text, "\n") > 200 {
		return nil
	}
	if strict && strings.ContainsAny(text, "{}") {
		return nil
	}
	text = cCommRe.ReplaceAllString(text, "")
	var out []string
	seen := map[string]bool{}
	for _, st := range splitStatements(text) {
		st = strings.TrimSpace(st)
		if st == "" {
			continue
		}
		m := declRe.FindStringSubmatch(strings.Join(strings.Fields(st), " "))
		if m == nil {
			if strict {
				return nil
			}
			continue
		}
		if n := m[1]; len(n) >= 3 && !cKeywords[n] && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func (n *Node) addSym(name, kind string) {
	for _, s := range n.Syms {
		if s.Name == name {
			return
		}
	}
	n.Syms = append(n.Syms, Sym{name, kind})
}

// nodeSymbols implements §7.4 "Narrative symbol extraction". parts must still be attached.
func (b *builder) nodeSymbols(i int) {
	n := b.pg.Nodes[i]
	if n.Kind == "api" {
		return
	}
	title := n.Title
	if m := ptxRe.FindStringSubmatch(title); m != nil {
		for _, part := range strings.Split(m[2], "/") {
			if part = strings.TrimSpace(part); part != "" {
				n.addSym(part, "ptx-instruction")
			}
		}
	}
	var pres []*html.Node
	for _, p := range n.parts {
		pres = append(pres, findAll(p, func(x *html.Node) bool { return isEl(x, "pre") })...)
		if isEl(p, "pre") {
			pres = append(pres, p)
		}
	}
	if fnHeadRe.MatchString(title) {
		n.addSym(strings.TrimSuffix(title, "()"), "function")
		if len(pres) > 0 {
			for _, nm := range declNames(rawPre(pres[0]), false) {
				n.addSym(nm, "function")
			}
		}
	}
	target := n
	loose := false
	if t := strings.ToLower(title); t == "synopsis" || t == "prototype" || t == "prototypes" {
		loose = true
		if n.Parent >= 0 && t == "synopsis" {
			target = b.pg.Nodes[n.Parent]
		}
	}
	for _, pre := range pres {
		for _, nm := range declNames(rawPre(pre), !loose) {
			target.addSym(nm, "function")
		}
	}
}

// splitStatements splits a code block into declarations: at ';', or at a column-0 line start once
// parentheses are balanced and the previous line ended with ')' (cuBLAS-style blocks omit ';').
func splitStatements(text string) []string {
	var out []string
	var acc strings.Builder
	depth := 0
	flush := func() {
		if t := strings.TrimSpace(acc.String()); t != "" {
			out = append(out, t)
		}
		acc.Reset()
	}
	for _, line := range strings.Split(text, "\n") {
		if depth == 0 && line != "" && line[0] != ' ' && line[0] != '\t' {
			if t := strings.TrimSpace(acc.String()); strings.HasSuffix(t, ")") {
				flush()
			}
		}
		for _, r := range line {
			switch r {
			case '(':
				depth++
			case ')':
				depth--
			case ';':
				if depth <= 0 {
					flush()
					depth = 0
					continue
				}
			}
			acc.WriteRune(r)
		}
		acc.WriteByte('\n')
	}
	flush()
	return out
}
