package postgres

import (
	"strings"
	"testing"
)

func TestMigration0113EventReliabilityValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	const filename = "0113_event_reliability.sql"
	pg := findMigration(loadMigrationsFor(defaultDialect), filename)
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS domain_events",
		"seq BIGSERIAL PRIMARY KEY",
		"idx_domain_events_changeset_seq",
		"idx_domain_events_slice_seq",
		"idx_domain_events_recipient_seq",
		"idx_domain_events_account_seq",
		"idx_domain_events_run_seq",
		"idx_domain_events_created_at",
		"uq_notifications_recipient_dedupe",
		"WHERE dedupe_key <> ''",
		"ADD COLUMN IF NOT EXISTS attempts integer NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS last_error text NOT NULL DEFAULT ''::text",
		"ADD COLUMN IF NOT EXISTS failed_at timestamp with time zone",
		"idx_webhook_events_failed_at",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres %s missing %q:\n%s", filename, want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), filename)
	if len(my.statements) == 0 {
		t.Fatalf("mysql %s has no statements", filename)
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql %s statement %d is comment-only: %q", filename, i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.Contains(upperSQL, "CREATE INDEX IF NOT EXISTS") || strings.Contains(upperSQL, "CREATE UNIQUE INDEX IF NOT EXISTS") {
			t.Fatalf("mysql %s uses unsupported IF NOT EXISTS on CREATE INDEX: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, "ADD COLUMN IF NOT EXISTS") {
			t.Fatalf("mysql %s uses unsupported ADD COLUMN IF NOT EXISTS: %s", filename, stmt)
		}
		if strings.HasPrefix(upperSQL, "CREATE INDEX") && strings.Contains(upperSQL, " WHERE ") {
			t.Fatalf("mysql %s uses unsupported partial index WHERE clause: %s", filename, stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS domain_events",
		"seq BIGINT NOT NULL AUTO_INCREMENT",
		"idx_domain_events_changeset_seq",
		"idx_domain_events_slice_seq",
		"idx_domain_events_recipient_seq",
		"idx_domain_events_account_seq",
		"idx_domain_events_run_seq",
		"idx_domain_events_created_at",
		"dedupe_key_unique",
		"VIRTUAL",
		"uq_notifications_recipient_dedupe",
		"ADD COLUMN attempts INT NOT NULL DEFAULT 0",
		"ADD COLUMN last_error TEXT NULL",
		"ADD COLUMN failed_at DATETIME(6) NULL",
		"idx_webhook_events_failed_at",
	} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql %s missing %q:\n%s", filename, want, myJoined)
		}
	}
}
