package fileschema

import (
	"fmt"
	"strings"
)

// FrontmatterPredicate represents a single `fm:key=value` metadata filter
// parsed out of a repository search query.
type FrontmatterPredicate struct {
	Key   string
	Value string
}

// ParseFrontmatterQuery splits `fm:key=value` tokens out of a search query and
// returns the parsed predicates along with the remaining free-text query.
// Quoted values like `fm:owner="growth agent"` are supported.
func ParseFrontmatterQuery(raw string) ([]FrontmatterPredicate, string) {
	tokens := splitQueryTokens(raw)
	var preds []FrontmatterPredicate
	var rest []string
	for _, tok := range tokens {
		if len(tok) > 3 && strings.EqualFold(tok[:3], "fm:") {
			expr := tok[3:]
			if eq := strings.IndexByte(expr, '='); eq > 0 {
				k := strings.TrimSpace(expr[:eq])
				v := strings.TrimSpace(expr[eq+1:])
				v = strings.Trim(v, `"'`)
				if k != "" {
					preds = append(preds, FrontmatterPredicate{Key: k, Value: v})
					continue
				}
			}
		}
		rest = append(rest, tok)
	}
	return preds, strings.TrimSpace(strings.Join(rest, " "))
}

// MatchesFrontmatter reports whether Markdown file content contains YAML
// frontmatter satisfying every predicate (case-insensitive value match; list
// values match if any element matches).
func MatchesFrontmatter(content []byte, predicates []FrontmatterPredicate) (map[string]any, bool) {
	if len(predicates) == 0 {
		return nil, true
	}
	fm, found, err := ExtractMarkdownFrontmatter(content)
	if err != nil || !found {
		return nil, false
	}
	for _, pred := range predicates {
		val, ok := lookupFrontmatterKey(fm, pred.Key)
		if !ok || !frontmatterValueMatches(val, pred.Value) {
			return nil, false
		}
	}
	return fm, true
}

func lookupFrontmatterKey(fm map[string]any, key string) (any, bool) {
	if v, ok := fm[key]; ok {
		return v, true
	}
	// Support dot-separated nested keys and case-insensitive top-level keys.
	parts := strings.Split(key, ".")
	var cur any = fm
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, exact := m[part]; exact {
			cur = v
			continue
		}
		matched := false
		for mk, mv := range m {
			if strings.EqualFold(mk, part) {
				cur = mv
				matched = true
				break
			}
		}
		if !matched {
			return nil, false
		}
	}
	return cur, true
}

func frontmatterValueMatches(val any, want string) bool {
	if val == nil {
		return strings.EqualFold(want, "null")
	}
	switch x := val.(type) {
	case string:
		return strings.EqualFold(strings.TrimSpace(x), want)
	case []any:
		for _, elem := range x {
			if frontmatterValueMatches(elem, want) {
				return true
			}
		}
		return false
	default:
		return strings.EqualFold(strings.TrimSpace(fmt.Sprint(x)), want)
	}
}

func splitQueryTokens(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			cur.WriteByte(ch)
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
