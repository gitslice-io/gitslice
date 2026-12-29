package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/storage"
)

// EventStore persists and leases durable workflow_events for event fan-out and Git mirrors.
type EventStore struct {
	db *sql.DB
}

func (s *EventStore) AppendEvent(ctx context.Context, event storage.Event) (*storage.Event, error) {
	return appendEvent(ctx, s.db, event)
}

func normalizeEventRow(event storage.Event) (storage.Event, []byte, string, error) {
	if event.ID == "" {
		id, err := objectid.RandomID("evt")
		if err != nil {
			return event, nil, "", err
		}
		event.ID = id
	}
	if event.RootEventID == "" {
		event.RootEventID = event.ID
	}
	if event.TrustLevel == "" {
		event.TrustLevel = "trusted"
	}
	if event.AccountID == "" && len(event.ChangedPaths) > 0 {
		trimmed := strings.TrimPrefix(strings.TrimSpace(event.ChangedPaths[0]), "/")
		if seg, _, _ := strings.Cut(trimmed, "/"); seg != "" {
			event.AccountID = seg
		}
	}
	paths, err := json.Marshal(nonNil(event.ChangedPaths))
	if err != nil {
		return event, nil, "", err
	}
	payload := strings.TrimSpace(event.Data)
	if payload == "" || !json.Valid([]byte(payload)) {
		payload = "{}"
	}
	if event.CreatedAt.IsZero() {
		event.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	return event, paths, payload, nil
}

func appendEvent(ctx context.Context, db dbtx, event storage.Event) (*storage.Event, error) {
	ev, paths, payload, err := normalizeEventRow(event)
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `
		insert into workflow_events(
			id, account_id, kind, root_event_id, causal_depth, trust_level,
			actor_subject_id, changeset_id, patchset_id, commit_id, target_ref, tag_name,
			slice_id, issue_id, changed_paths_json, payload_json, created_at
		) values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
	`, ev.ID, ev.AccountID, ev.Kind, ev.RootEventID, ev.CausalDepth, ev.TrustLevel,
		ev.ActorSubjectID, nullStr(ev.ChangesetID), nullStr(ev.PatchsetID), nullStr(ev.CommitID),
		ev.TargetRef, ev.TagName, nullStr(ev.SliceID), nullStr(ev.IssueID), string(paths), payload, ev.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

func appendEventsTx(ctx context.Context, tx *sql.Tx, events []storage.Event) error {
	if len(events) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`
		insert into workflow_events(
			id, account_id, kind, root_event_id, causal_depth, trust_level,
			actor_subject_id, changeset_id, patchset_id, commit_id, target_ref, tag_name,
			slice_id, issue_id, changed_paths_json, payload_json, created_at
		) values `)
	args := make([]any, 0, len(events)*17)
	baseTime := time.Now().UTC().Truncate(time.Microsecond)
	for i, event := range events {
		if event.CreatedAt.IsZero() {
			event.CreatedAt = baseTime.Add(time.Duration(i) * time.Microsecond)
		}
		ev, paths, payload, err := normalizeEventRow(event)
		if err != nil {
			return err
		}
		if i > 0 {
			b.WriteString(", ")
		}
		base := len(args) + 1
		b.WriteString(fmt.Sprintf(
			"($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			base, base+1, base+2, base+3, base+4, base+5, base+6, base+7, base+8,
			base+9, base+10, base+11, base+12, base+13, base+14, base+15, base+16,
		))
		args = append(args,
			ev.ID, ev.AccountID, ev.Kind, ev.RootEventID, ev.CausalDepth, ev.TrustLevel,
			ev.ActorSubjectID, nullStr(ev.ChangesetID), nullStr(ev.PatchsetID), nullStr(ev.CommitID),
			ev.TargetRef, ev.TagName, nullStr(ev.SliceID), nullStr(ev.IssueID), string(paths), payload, ev.CreatedAt,
		)
	}
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
}

func (s *EventStore) ClaimEvents(ctx context.Context, limit int, lease time.Duration) ([]storage.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]storage.Event, error) {
		rows, err := tx.QueryContext(ctx, `
			select id, account_id, kind, root_event_id, causal_depth, trust_level,
			       actor_subject_id, changeset_id, patchset_id, commit_id, target_ref, tag_name,
			       slice_id, issue_id, changed_paths_json, payload_json, created_at
			from workflow_events
			where fanned_out_at is null and failed_at is null and (lease_until is null or lease_until < $2)
			order by created_at, id
			limit $1
			for update skip locked
		`, limit, now)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []storage.Event
		var ids []string
		for rows.Next() {
			var event storage.Event
			var csID, psID, commitID, sliceID, issueID, pathsStr, payloadStr sql.NullString
			if err := rows.Scan(
				&event.ID, &event.AccountID, &event.Kind, &event.RootEventID, &event.CausalDepth, &event.TrustLevel,
				&event.ActorSubjectID, &csID, &psID, &commitID, &event.TargetRef, &event.TagName,
				&sliceID, &issueID, &pathsStr, &payloadStr, &event.CreatedAt,
			); err != nil {
				return nil, err
			}
			event.ChangesetID = csID.String
			event.PatchsetID = psID.String
			event.CommitID = commitID.String
			event.SliceID = sliceID.String
			event.IssueID = issueID.String
			event.Data = payloadStr.String
			if pathsStr.Valid && pathsStr.String != "" {
				if err := json.Unmarshal([]byte(pathsStr.String), &event.ChangedPaths); err != nil {
					return nil, err
				}
			}
			out = append(out, event)
			ids = append(ids, event.ID)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, nil
		}
		inSQL, inArgs := inClauseStrings(2, ids)
		updArgs := append([]any{leaseUntil}, inArgs...)
		if _, err := tx.ExecContext(ctx, `
			update workflow_events set lease_until = $1 where id in (`+inSQL+`)
		`, updArgs...); err != nil {
			return nil, err
		}
		sortEventsOldestFirst(out)
		return out, nil
	})
}

func (s *EventStore) CompleteEvent(ctx context.Context, eventID string) error {
	_, err := s.db.ExecContext(ctx, `
		update workflow_events set fanned_out_at = now(), lease_until = null
		where id = $1 and fanned_out_at is null
	`, eventID)
	return err
}

const (
	defaultMaxEventAttempts = 10
	maxEventErrorBytes      = 2000
)

func (s *EventStore) FailEvent(ctx context.Context, eventID, errMsg string, maxAttempts int) error {
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxEventAttempts
	}
	errMsg = strings.TrimSpace(errMsg)
	if len(errMsg) > maxEventErrorBytes {
		errMsg = errMsg[:maxEventErrorBytes]
	}
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		update workflow_events
		set failed_at = case when attempts + 1 >= $3 then $4 else failed_at end,
		    lease_until = case when attempts + 1 >= $3 then null else lease_until end,
		    attempts = attempts + 1,
		    last_error = $2
		where id = $1 and fanned_out_at is null and failed_at is null
	`, eventID, errMsg, maxAttempts, now)
	return err
}

const pruneEventsBatchSize = 1000

func (s *EventStore) PruneEvents(ctx context.Context, before time.Time) error {
	cutoff := before.UTC()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ids, err := querySlice(ctx, s.db, scanString, `
			select id
			from workflow_events
			where (fanned_out_at is not null and fanned_out_at < $1)
			   or (failed_at is not null and failed_at < $1)
			order by created_at asc, id asc
			limit $2
		`, cutoff, pruneEventsBatchSize)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		inSQL, inArgs := inClauseStrings(1, ids)
		if _, err := s.db.ExecContext(ctx, `delete from workflow_events where id in (`+inSQL+`)`, inArgs...); err != nil {
			return err
		}
		if len(ids) < pruneEventsBatchSize {
			return nil
		}
	}
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func sortEventsOldestFirst(events []storage.Event) {
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && (events[j].CreatedAt.Before(events[j-1].CreatedAt) ||
			(events[j].CreatedAt.Equal(events[j-1].CreatedAt) && events[j].ID < events[j-1].ID)); j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}

var _ storage.EventStore = (*EventStore)(nil)
