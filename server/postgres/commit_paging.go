package postgres

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func scanCommitHitRow(rows *sql.Rows) (*corev1.Commit, time.Time, error) {
	var commit corev1.Commit
	var parentJSON, changedJSON []byte
	var createdAt, committedAt time.Time
	if err := rows.Scan(&commit.Id, &parentJSON, &commit.RootTreeId, &commit.Author, &commit.Message, &createdAt, &changedJSON, &committedAt); err != nil {
		return nil, time.Time{}, err
	}
	commit.CreatedAt = formatTime(createdAt)
	if err := decodeJSON(parentJSON, &commit.ParentIds); err != nil {
		return nil, time.Time{}, err
	}
	if err := decodeJSON(changedJSON, &commit.ChangedPaths); err != nil {
		return nil, time.Time{}, err
	}
	return &commit, committedAt, nil
}

func normalizeCommitListLimit(limit int) int {
	return storage.NormalizeCommitListLimit(limit)
}

func commitPageTokenForCommit(commit *corev1.Commit) (string, error) {
	return storage.CommitPageTokenForCommit(commit)
}

func encodeCommitPageToken(commitID string, committedAt time.Time) (string, error) {
	return storage.EncodeCommitPageToken(commitID, committedAt)
}

func decodeCommitPageToken(token string) (*storage.CommitPageCursor, error) {
	return storage.DecodeCommitPageToken(token)
}

func normalizeCommitPathPrefixes(prefixes []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		prefix = strings.TrimRight(prefix, "/")
		if prefix == "" {
			prefix = "/"
		}
		if _, ok := seen[prefix]; ok {
			continue
		}
		seen[prefix] = struct{}{}
		out = append(out, prefix)
	}
	sort.Strings(out)
	return out
}

func commitPathPrefixWhere(refName string, prefixes []string) (string, []any) {
	args := []any{refName}
	clauses := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		if prefix == "/" {
			clauses = append(clauses, "true")
			continue
		}
		exact := len(args) + 1
		pattern := len(args) + 2
		clauses = append(clauses, fmt.Sprintf("(cp.path = $%d or cp.path like $%d escape '\\')", exact, pattern))
		args = append(args, prefix, likePrefixPattern(prefix))
	}
	return "cp.target_ref = $1 and (" + strings.Join(clauses, " or ") + ")", args
}

func currentPathEntityPrefixWhere(refName string, prefixes []string) (string, []any) {
	args := []any{refName}
	clauses := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		if prefix == "/" {
			clauses = append(clauses, "true")
			continue
		}
		exact := len(args) + 1
		pattern := len(args) + 2
		clauses = append(clauses, fmt.Sprintf("(cpe.path = $%d or cpe.path like $%d escape '\\')", exact, pattern))
		args = append(args, prefix, likePrefixPattern(prefix))
	}
	return "cpe.target_ref = $1 and (" + strings.Join(clauses, " or ") + ")", args
}

func normalizeHistoryEntityRefs(refs []HistoryEntityRef) []HistoryEntityRef {
	byKey := map[string]int{}
	out := make([]HistoryEntityRef, 0, len(refs))
	for _, ref := range refs {
		ref.AccountID = strings.TrimSpace(ref.AccountID)
		ref.EntityID = strings.TrimSpace(ref.EntityID)
		if ref.AccountID == "" || ref.EntityID == "" {
			continue
		}
		if ref.BeforeCommittedAt != nil {
			t := ref.BeforeCommittedAt.UTC()
			ref.BeforeCommittedAt = &t
		}
		key := ref.AccountID + "\x00" + ref.EntityID
		if idx, ok := byKey[key]; ok {
			if widerTimeBound(ref.BeforeCommittedAt, out[idx].BeforeCommittedAt) {
				out[idx].BeforeCommittedAt = cloneTimePtr(ref.BeforeCommittedAt)
			}
			continue
		}
		byKey[key] = len(out)
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AccountID == out[j].AccountID {
			return out[i].EntityID < out[j].EntityID
		}
		return out[i].AccountID < out[j].AccountID
	})
	return out
}

// commitEntityRefWhere selects the changes of the given entities on refName.
// The entities go in as arrays joined with unnest, keeping parameter count
// constant regardless of entity count. When any ref carries a BeforeCommittedAt
// cutoff (from copy/extraction lineage), commits for that ancestor entity are
// restricted strictly to committed_at < BeforeCommittedAt.
func commitEntityRefWhere(d sqldb.Dialect, refName string, refs []HistoryEntityRef) (string, []any) {
	hasBounded := false
	for _, ref := range refs {
		if ref.BeforeCommittedAt != nil {
			hasBounded = true
			break
		}
	}
	if dialectOrDefault(d).SupportsArrayParams() {
		accounts := make([]string, 0, len(refs))
		entities := make([]string, 0, len(refs))
		if !hasBounded {
			for _, ref := range refs {
				accounts = append(accounts, ref.AccountID)
				entities = append(entities, ref.EntityID)
			}
			return "ce.target_ref = $1 and (ce.account_id, ce.entity_id) in (" +
					"select r.account_id, r.entity_id from unnest($2::text[], $3::text[]) as r(account_id, entity_id))",
				[]any{refName, accounts, entities}
		}
		cutoffs := make([]string, 0, len(refs))
		for _, ref := range refs {
			accounts = append(accounts, ref.AccountID)
			entities = append(entities, ref.EntityID)
			if ref.BeforeCommittedAt != nil {
				cutoffs = append(cutoffs, ref.BeforeCommittedAt.UTC().Format(time.RFC3339Nano))
			} else {
				cutoffs = append(cutoffs, "")
			}
		}
		return "ce.target_ref = $1 and exists (" +
				"select 1 from unnest($2::text[], $3::text[], $4::text[]) as r(account_id, entity_id, before_at) " +
				"where ce.account_id = r.account_id and ce.entity_id = r.entity_id " +
				"and (r.before_at = '' or ce.committed_at < r.before_at::timestamptz))",
			[]any{refName, accounts, entities, cutoffs}
	}
	if !hasBounded {
		args := make([]any, 0, 1+len(refs)*2)
		args = append(args, refName)
		for _, ref := range refs {
			args = append(args, ref.AccountID, ref.EntityID)
		}
		return "ce.target_ref = $1 and (ce.account_id, ce.entity_id) in (" +
				sqldb.ValuesClause(2, len(refs), 2) + ")",
			args
	}
	var unbounded []HistoryEntityRef
	var bounded []HistoryEntityRef
	for _, ref := range refs {
		if ref.BeforeCommittedAt != nil {
			bounded = append(bounded, ref)
		} else {
			unbounded = append(unbounded, ref)
		}
	}
	args := []any{refName}
	parts := make([]string, 0, 1+len(bounded))
	if len(unbounded) > 0 {
		start := len(args) + 1
		for _, ref := range unbounded {
			args = append(args, ref.AccountID, ref.EntityID)
		}
		parts = append(parts, "(ce.account_id, ce.entity_id) in ("+sqldb.ValuesClause(start, len(unbounded), 2)+")")
	}
	for _, ref := range bounded {
		p1 := len(args) + 1
		p2 := len(args) + 2
		p3 := len(args) + 3
		parts = append(parts, fmt.Sprintf("(ce.account_id = $%d and ce.entity_id = $%d and ce.committed_at < $%d)", p1, p2, p3))
		args = append(args, ref.AccountID, ref.EntityID, ref.BeforeCommittedAt.UTC())
	}
	return "ce.target_ref = $1 and (" + strings.Join(parts, " or ") + ")", args
}

func shiftPostgresPlaceholders(query string, offset int) string {
	if offset == 0 {
		return query
	}
	var b strings.Builder
	for i := 0; i < len(query); i++ {
		if query[i] != '$' || i+1 >= len(query) || query[i+1] < '0' || query[i+1] > '9' {
			b.WriteByte(query[i])
			continue
		}
		j := i + 1
		n := 0
		for j < len(query) && query[j] >= '0' && query[j] <= '9' {
			n = n*10 + int(query[j]-'0')
			j++
		}
		b.WriteString(fmt.Sprintf("$%d", n+offset))
		i = j - 1
	}
	return b.String()
}
