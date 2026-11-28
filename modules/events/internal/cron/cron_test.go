package cron

import (
	"errors"
	"testing"
	"time"
)

func TestSpecNextAndMacros(t *testing.T) {
	sydney, err := time.LoadLocation("Australia/Sydney")
	if err != nil {
		t.Fatal(err)
	}
	utc := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	at := utc("2026-11-01T09:00:00Z")

	tests := []struct {
		name  string
		spec  Spec
		after time.Time
		want  time.Time
		none  bool
	}{
		{
			name:  "interval before its start fires at the start",
			spec:  Spec{Kind: KindInterval, EverySeconds: 3600, Start: utc("2026-10-01T00:30:00Z")},
			after: utc("2026-10-01T00:00:00Z"),
			want:  utc("2026-10-01T00:30:00Z"),
		},
		{
			name:  "interval after days down stays on its grid",
			spec:  Spec{Kind: KindInterval, EverySeconds: 3600, Start: utc("2026-10-01T00:30:00Z")},
			after: utc("2026-10-04T07:12:00Z"),
			want:  utc("2026-10-04T07:30:00Z"),
		},
		{
			name:  "interval exact slot advances to the next",
			spec:  Spec{Kind: KindInterval, EverySeconds: 3600, Start: utc("2026-10-01T00:30:00Z")},
			after: utc("2026-10-01T02:30:00Z"),
			want:  utc("2026-10-01T03:30:00Z"),
		},
		{
			name:  "@hourly macro fires at top of next hour",
			spec:  Spec{Kind: KindCron, Cron: "@hourly"},
			after: utc("2026-07-01T00:15:00Z"),
			want:  utc("2026-07-01T01:00:00Z"),
		},
		{
			name:  "@weekly macro fires on Sunday midnight",
			spec:  Spec{Kind: KindCron, Cron: "@weekly"},
			after: utc("2026-11-28T12:00:00Z"), // Saturday
			want:  utc("2026-11-29T00:00:00Z"), // Sunday
		},
		{
			name:  "cron reads the hour in the instance timezone",
			spec:  Spec{Kind: KindCron, Cron: "0 9 * * *", TimeZone: sydney.String()},
			after: utc("2026-07-01T00:00:00Z"),
			want:  utc("2026-07-01T23:00:00Z"),
		},
		{
			name:  "cron keeps local time across spring-forward change",
			spec:  Spec{Kind: KindCron, Cron: "0 9 * * *", TimeZone: sydney.String()},
			after: utc("2026-10-04T00:00:00Z"),
			want:  utc("2026-10-04T22:00:00Z"),
		},
		{
			name:  "cron in a skipped DST hour moves to the next day",
			spec:  Spec{Kind: KindCron, Cron: "30 2 * * *", TimeZone: sydney.String()},
			after: utc("2026-10-03T15:00:00Z"),
			want:  utc("2026-10-04T15:30:00Z"),
		},
		{
			name:  "cron in a repeated DST hour fires once",
			spec:  Spec{Kind: KindCron, Cron: "30 2 * * *", TimeZone: sydney.String()},
			after: utc("2026-04-04T15:31:00Z"),
			want:  utc("2026-04-05T16:30:00Z"),
		},
		{
			name:  "stepped range in cron fields",
			spec:  Spec{Kind: KindCron, Cron: "*/15 8-10 * * *"},
			after: utc("2026-07-01T08:16:00Z"),
			want:  utc("2026-07-01T08:30:00Z"),
		},
		{
			name:  "once before its time fires once",
			spec:  Spec{Kind: KindOnce, At: &at},
			after: utc("2026-10-01T00:00:00Z"),
			want:  at,
		},
		{
			name:  "once at or after its time never fires again",
			spec:  Spec{Kind: KindOnce, At: &at},
			after: at,
			none:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.spec.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			got, ok, err := tt.spec.Next(tt.after)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if ok == tt.none {
				t.Fatalf("Next ok = %v, want %v", ok, !tt.none)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("Next = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSpecValidationRejectsInvalidSpecs(t *testing.T) {
	tests := []Spec{
		{Kind: KindCron, Cron: "* *"},
		{Kind: KindCron, Cron: "60 * * * *"},
		{Kind: KindCron, Cron: "0 * * * *", TimeZone: "Mars/Olympus"},
		{Kind: KindInterval, EverySeconds: 30},
		{Kind: KindOnce},
		{Kind: "bogus"},
	}
	for _, spec := range tests {
		if err := spec.Validate(); !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("Validate(%+v) = %v, want ErrInvalidSpec", spec, err)
		}
	}
	if _, _, err := (Spec{Kind: KindCron, Cron: "0 0 30 2 *"}).Next(time.Now().UTC()); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Next for impossible date = %v, want ErrInvalidSpec", err)
	}
}
