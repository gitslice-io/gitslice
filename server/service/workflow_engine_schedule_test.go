package service

import (
	"testing"
	"time"
)

func TestParseCron5AndNextFire(t *testing.T) {
	t.Run("every 15 minutes", func(t *testing.T) {
		from := time.Date(2026, 12, 30, 10, 7, 30, 0, time.UTC)
		got := nextCronFire("*/15 * * * *", "UTC", from)
		want := time.Date(2026, 12, 30, 10, 15, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("daily schedule in timezone", func(t *testing.T) {
		// 2026-12-30 13:30 UTC is 05:30 America/Los_Angeles (PST = UTC-8).
		// Cron "0 6 * * *" in America/Los_Angeles should fire at 06:00 PST = 14:00 UTC.
		from := time.Date(2026, 12, 30, 13, 30, 0, 0, time.UTC)
		got := nextCronFire("0 6 * * *", "America/Los_Angeles", from)
		want := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("sunday accepts both 0 and 7", func(t *testing.T) {
		// 2026-12-30 is a Wednesday; next Sunday is 2027-01-03.
		from := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		want := time.Date(2027, 1, 3, 19, 0, 0, 0, time.UTC)
		for _, expr := range []string{"0 19 * * 0", "0 19 * * 7"} {
			got := nextCronFire(expr, "UTC", from)
			if !got.Equal(want) {
				t.Fatalf("expr %q: got %s, want %s", expr, got, want)
			}
		}
	})

	t.Run("range step and list semantics", func(t *testing.T) {
		sched, err := parseCron5("5,20-30/5 9-11 * 1,12 1-5")
		if err != nil {
			t.Fatalf("parseCron5: %v", err)
		}
		for _, m := range []int{5, 20, 25, 30} {
			if !sched.minutes[m] {
				t.Fatalf("expected minute %d enabled", m)
			}
		}
		if sched.minutes[15] || sched.minutes[21] {
			t.Fatalf("unexpected minute enabled")
		}
		if !sched.months[1] || !sched.months[12] || sched.months[6] {
			t.Fatalf("unexpected month mask")
		}
	})

	t.Run("dom and dow restricted use OR semantics", func(t *testing.T) {
		// 2026-12-30 is Wednesday. Next Friday is 2027-01-01 (both 1st and Friday),
		// so test from Thursday 2026-12-31 12:00 UTC with "0 8 15 * 5" (15th OR Friday).
		from := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
		got := nextCronFire("0 8 15 * 5", "UTC", from)
		want := time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("invalid expressions rejected and nextCronFire falls back to +1h", func(t *testing.T) {
		invalid := []string{
			"",
			"* * *",
			"60 * * * *",
			"* 24 * * *",
			"* * 0 * *",
			"* * * 13 *",
			"* * * * 8",
			"*/0 * * * *",
			"10-5 * * * *",
			"1,,2 * * * *",
			"abc * * * *",
		}
		for _, expr := range invalid {
			if _, err := parseCron5(expr); err == nil {
				t.Errorf("parseCron5(%q) unexpectedly succeeded", expr)
			}
		}
		from := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		got := nextCronFire("not a cron", "Invalid/Zone", from)
		want := from.Add(time.Hour)
		if !got.Equal(want) {
			t.Fatalf("fallback got %s, want %s", got, want)
		}
	})
}
