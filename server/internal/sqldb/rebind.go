package sqldb

import (
	"fmt"
	"strconv"
	"strings"
)

// RebindQuestion converts PostgreSQL-style positional placeholders ($1, $2, ...)
// into '?' placeholders and reorders/duplicates args accordingly for drivers
// such as MySQL and TiDB. Single-quoted string literals, double-quoted
// identifiers, backtick-quoted identifiers, line comments (--), and block
// comments (/* ... */) are preserved untouched.
func RebindQuestion(query string, args []any) (string, []any) {
	if !strings.ContainsRune(query, '$') {
		return query, args
	}
	rewritten, slots := RebindQuestionWithSlots(query, false)
	if len(slots) == 0 {
		return query, args
	}
	rebound := make([]any, 0, len(slots))
	for _, idx := range slots {
		if idx < 1 || idx > len(args) {
			return query, args
		}
		rebound = append(rebound, args[idx-1])
	}
	return rewritten, rebound
}

// RebindQuestionWithSlots converts PostgreSQL-style positional placeholders
// ($1, $2, ...) into '?' placeholders and returns the 1-based parameter slot
// index for each emitted '?'. When rewriteNow is true, bare now() calls outside
// string literals and comments are rewritten to now(6) so MySQL/TiDB preserve
// microsecond timestamp precision matching PostgreSQL.
func RebindQuestionWithSlots(query string, rewriteNow bool) (string, []int) {
	hasDollar := strings.ContainsRune(query, '$')
	if !hasDollar && !rewriteNow {
		return query, nil
	}
	var out strings.Builder
	out.Grow(len(query) + 8)
	var slots []int
	n := len(query)
	for i := 0; i < n; {
		c := query[i]
		// Single-quoted string literal (handles '' escapes).
		if c == '\'' {
			out.WriteByte(c)
			i++
			for i < n {
				out.WriteByte(query[i])
				if query[i] == '\'' {
					if i+1 < n && query[i+1] == '\'' {
						out.WriteByte(query[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Double-quoted identifier (handles "" escapes).
		if c == '"' {
			out.WriteByte(c)
			i++
			for i < n {
				out.WriteByte(query[i])
				if query[i] == '"' {
					if i+1 < n && query[i+1] == '"' {
						out.WriteByte(query[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Backtick-quoted identifier (handles `` escapes).
		if c == '`' {
			out.WriteByte(c)
			i++
			for i < n {
				out.WriteByte(query[i])
				if query[i] == '`' {
					if i+1 < n && query[i+1] == '`' {
						out.WriteByte(query[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Line comment.
		if c == '-' && i+1 < n && query[i+1] == '-' {
			for i < n && query[i] != '\n' {
				out.WriteByte(query[i])
				i++
			}
			continue
		}
		// Block comment.
		if c == '/' && i+1 < n && query[i+1] == '*' {
			out.WriteString("/*")
			i += 2
			for i < n {
				if query[i] == '*' && i+1 < n && query[i+1] == '/' {
					out.WriteString("*/")
					i += 2
					break
				}
				out.WriteByte(query[i])
				i++
			}
			continue
		}
		// Positional placeholder $1..$N.
		if c == '$' && i+1 < n && query[i+1] >= '1' && query[i+1] <= '9' {
			j := i + 1
			for j < n && query[j] >= '0' && query[j] <= '9' {
				j++
			}
			idx, err := strconv.Atoi(query[i+1 : j])
			if err == nil && idx >= 1 {
				out.WriteByte('?')
				slots = append(slots, idx)
				i = j
				continue
			}
		}
		// Bare now() -> now(6) for MySQL/TiDB microsecond precision.
		if rewriteNow && (c == 'n' || c == 'N') && i+5 <= n &&
			(i == 0 || (!isSQLIdentChar(query[i-1]) && query[i-1] != '.')) &&
			strings.EqualFold(query[i:i+3], "now") {
			j := i + 3
			for j < n && (query[j] == ' ' || query[j] == '\t') {
				j++
			}
			if j < n && query[j] == '(' {
				k := j + 1
				for k < n && (query[k] == ' ' || query[k] == '\t') {
					k++
				}
				if k < n && query[k] == ')' {
					out.WriteString("now(6)")
					i = k + 1
					continue
				}
			}
		}
		out.WriteByte(c)
		i++
	}
	return out.String(), slots
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// InClause returns a comma-separated placeholder list "$start, $start+1, ..."
// of length count for portable IN (...) predicates.
func InClause(startIndex, count int) string {
	if count <= 0 {
		return ""
	}
	var b strings.Builder
	for i := 0; i < count; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(startIndex + i))
	}
	return b.String()
}

// ValuesClause returns a multi-row VALUES tuple list:
// "($1, $2), ($3, $4), ..." for rowCount rows of colCount columns starting at
// startIndex.
func ValuesClause(startIndex, rowCount, colCount int) string {
	if rowCount <= 0 || colCount <= 0 {
		return ""
	}
	var b strings.Builder
	idx := startIndex
	for r := 0; r < rowCount; r++ {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for c := 0; c < colCount; c++ {
			if c > 0 {
				b.WriteString(", ")
			}
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(idx))
			idx++
		}
		b.WriteByte(')')
	}
	return b.String()
}

// AppendStrings appends each element of vals to args as an untyped any element.
func AppendStrings(args []any, vals []string) []any {
	for _, v := range vals {
		args = append(args, v)
	}
	return args
}

// AppendInt64s appends each element of vals to args as an untyped any element.
func AppendInt64s(args []any, vals []int64) []any {
	for _, v := range vals {
		args = append(args, v)
	}
	return args
}

// ChunkSlice invokes fn on consecutive slices of at most chunkSize items.
// Use this to keep multi-row VALUES and IN (...) statements comfortably below
// per-statement parameter limits across Postgres, MySQL/TiDB, and Spanner.
func ChunkSlice[T any](items []T, chunkSize int, fn func(chunk []T) error) error {
	if chunkSize <= 0 {
		return fmt.Errorf("sqldb: chunkSize must be positive, got %d", chunkSize)
	}
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		if err := fn(items[start:end]); err != nil {
			return err
		}
	}
	return nil
}
