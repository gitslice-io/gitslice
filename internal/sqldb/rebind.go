package sqldb

import (
	"fmt"
	"strconv"
	"strings"
)

// RebindQuestion converts PostgreSQL-style positional placeholders ($1, $2, ...)
// into '?' placeholders and reorders/duplicates args accordingly for drivers
// such as MySQL and TiDB. Single-quoted string literals, double-quoted
// identifiers, line comments (--), and block comments (/* ... */) are preserved
// untouched.
func RebindQuestion(query string, args []any) (string, []any) {
	if !strings.ContainsRune(query, '$') {
		return query, args
	}
	var out strings.Builder
	out.Grow(len(query))
	rebound := make([]any, 0, len(args))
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
			if err == nil && idx >= 1 && idx <= len(args) {
				out.WriteByte('?')
				rebound = append(rebound, args[idx-1])
				i = j
				continue
			}
		}
		out.WriteByte(c)
		i++
	}
	return out.String(), rebound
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
