package sqldb

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestRebindQuestionPreservesLiteralsAndDuplicatesRepeatedArgs(t *testing.T) {
	query := `
		select id, '$1 not a param', "col$2"
		from items -- ignore $3 comment
		/* also ignore $4 */
		where a = $1 and b = $2 and (c = $1 or d = 'it''s $2')
	`
	gotQ, gotArgs := RebindQuestion(query, []any{"alpha", 42})
	wantQ := `
		select id, '$1 not a param', "col$2"
		from items -- ignore $3 comment
		/* also ignore $4 */
		where a = ? and b = ? and (c = ? or d = 'it''s $2')
	`
	if gotQ != wantQ {
		t.Fatalf("RebindQuestion query mismatch:\ngot:  %q\nwant: %q", gotQ, wantQ)
	}
	wantArgs := []any{"alpha", 42, "alpha"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("RebindQuestion args = %#v, want %#v", gotArgs, wantArgs)
	}
}

func TestDialectBuildersAcrossEngines(t *testing.T) {
	pg := NewPostgresDialect(nil)
	tidb := NewMySQLDialect("tidb", nil)
	spanner := NewSpannerPGDialect(nil)

	if pg.RowLock(RowLockNoKeyUpdate) != "for no key update" {
		t.Fatalf("pg RowLockNoKeyUpdate = %q", pg.RowLock(RowLockNoKeyUpdate))
	}
	if tidb.RowLock(RowLockNoKeyUpdate) != "for update" || spanner.RowLock(RowLockNoKeyUpdate) != "for update" {
		t.Fatalf("unexpected non-PG RowLockNoKeyUpdate")
	}
	if !pg.SupportsSkipLocked() || !tidb.SupportsSkipLocked() || spanner.SupportsSkipLocked() {
		t.Fatalf("unexpected SupportsSkipLocked flags")
	}
	if !pg.SupportsReturning() || tidb.SupportsReturning() || !spanner.SupportsReturning() {
		t.Fatalf("unexpected SupportsReturning flags")
	}

	pgUpsert := pg.UpsertDoUpdateSQL("blobs", []string{"id", "size"}, []string{"id"}, []string{"size"}, 2)
	if pgUpsert != "insert into blobs(id, size) values ($1, $2), ($3, $4) on conflict (id) do update set size = excluded.size" {
		t.Fatalf("pg upsert = %q", pgUpsert)
	}

	tidbUpsert := tidb.UpsertDoUpdateSQL("blobs", []string{"id", "size"}, []string{"id"}, []string{"size"}, 2)
	reboundQ, reboundArgs := tidb.Rebind(tidbUpsert, []any{"b1", 10, "b2", 20})
	if reboundQ != "insert into blobs(id, size) values (?, ?), (?, ?) on duplicate key update size = values(size)" {
		t.Fatalf("tidb upsert = %q", reboundQ)
	}
	if !reflect.DeepEqual(reboundArgs, []any{"b1", 10, "b2", 20}) {
		t.Fatalf("tidb rebound args = %#v", reboundArgs)
	}

	tidbIgnore := tidb.UpsertDoNothingSQL("blob_slices", []string{"slice_id", "hash"}, []string{"slice_id", "hash"}, 2)
	if tidbIgnore != "insert ignore into blob_slices(slice_id, hash) values ($1, $2), ($3, $4)" {
		t.Fatalf("tidb ignore = %q", tidbIgnore)
	}

	if got := InClause(2, 3); got != "$2, $3, $4" {
		t.Fatalf("InClause = %q", got)
	}
}

func TestClassifyMySQLErrorCodeAndRetryTx(t *testing.T) {
	if ClassifyMySQLErrorCode(1062) != ErrKindUniqueViolation {
		t.Fatal("1062 should be ErrKindUniqueViolation")
	}
	if ClassifyMySQLErrorCode(1452) != ErrKindForeignKeyViolation {
		t.Fatal("1452 should be ErrKindForeignKeyViolation")
	}
	if ClassifyMySQLErrorCode(9007) != ErrKindRetryable || ClassifyMySQLErrorCode(1213) != ErrKindRetryable {
		t.Fatal("9007/1213 should be ErrKindRetryable")
	}

	transient := errors.New("write conflict")
	fatal := errors.New("constraint failed")
	d := NewMySQLDialect("tidb", func(err error) ErrorKind {
		if errors.Is(err, transient) {
			return ErrKindRetryable
		}
		return ErrKindNone
	})

	calls := 0
	out, err := RetryTx(context.Background(), d, 4, time.Millisecond, func() (string, error) {
		calls++
		if calls < 3 {
			return "", transient
		}
		return "done", nil
	})
	if err != nil || out != "done" || calls != 3 {
		t.Fatalf("RetryTx = (%q, %v) in %d calls", out, err, calls)
	}

	calls = 0
	_, err = RetryTx(context.Background(), d, 4, time.Millisecond, func() (string, error) {
		calls++
		return "", fatal
	})
	if !errors.Is(err, fatal) || calls != 1 {
		t.Fatalf("non-retryable = %v in %d calls", err, calls)
	}
}
