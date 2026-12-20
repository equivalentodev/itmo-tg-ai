package timeutil

import (
	"errors"
	"testing"
	"time"
)

func TestLoadZone(t *testing.T) {
	// Arrange: корректные имена IANA и типичные ошибки пользователя.
	valid := []string{"Europe/Moscow", "America/New_York", "UTC", "Asia/Tbilisi"}
	invalid := []string{"", "Local", "Mars/Base", "+03:00", "MSK+3", "europe moscow", "../etc/passwd"}

	for _, name := range valid {
		// Act
		loc, err := LoadZone(name)
		// Assert
		if err != nil || loc.String() != name {
			t.Errorf("LoadZone(%q) = %v, %v", name, loc, err)
		}
	}
	for _, name := range invalid {
		if _, err := LoadZone(name); !errors.Is(err, ErrUnknownZone) {
			t.Errorf("LoadZone(%q): ожидалась ErrUnknownZone, получено %v", name, err)
		}
	}
}

func TestParseInZoneHandlesDST(t *testing.T) {
	// Arrange: в Берлине 29.03.2026 02:00→03:00 (вперёд), 25.10.2026 03:00→02:00 (назад).
	berlin, _ := LoadZone("Europe/Berlin")
	cases := []struct {
		raw     string
		problem LocalProblem
		wantErr bool
	}{
		{"2026-03-29T02:30:00+01:00", LocalNonexistent, true},
		{"2026-10-25T02:30:00+02:00", LocalAmbiguous, true},
		{"2026-10-25T02:30:00+01:00", LocalAmbiguous, true},
		{"2026-10-25T04:00:00+01:00", LocalOK, false},
		{"2026-07-01T09:00:00+02:00", LocalOK, false},
		{"2026-07-01T09:00:00+03:00", LocalOK, true}, // смещение не берлинское
		{"2026-07-01T09:00:00Z", LocalOK, true},
		{"2026-07-01T09:00:00", LocalOK, true}, // без зоны
	}
	for _, c := range cases {
		// Act
		got, err := ParseInZone(c.raw, berlin)
		// Assert
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err=%v, wantErr=%v", c.raw, err, c.wantErr)
			continue
		}
		var zerr *ZonedTimeError
		if err != nil && errors.As(err, &zerr) && zerr.Problem != c.problem {
			t.Errorf("%s: problem=%q, want %q", c.raw, zerr.Problem, c.problem)
		}
		if err == nil && got.Location().String() != "Europe/Berlin" {
			t.Errorf("%s: location %s", c.raw, got.Location())
		}
	}
}

func TestParseDate(t *testing.T) {
	for _, ok := range []string{"2026-10-12", "2028-02-29"} {
		if _, err := ParseDate(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"12.10.2026", "2026-02-30", "2026-1-5", "", "завтра", "2026-10-12T00:00:00Z"} {
		if _, err := ParseDate(bad); err == nil {
			t.Errorf("%q должна быть отклонена", bad)
		}
	}
}

func TestWeekBounds(t *testing.T) {
	msk, _ := LoadZone("Europe/Moscow")
	cases := []struct{ now, mon, sun string }{
		// Граница месяца: среда 30.09.2026 → неделя 28.09–04.10.
		{"2026-09-30T12:00:00+03:00", "2026-09-28", "2026-10-04"},
		// Граница года: четверг 31.12.2026 → 28.12.2026–03.01.2027.
		{"2026-12-31T23:30:00+03:00", "2026-12-28", "2027-01-03"},
		// Воскресенье относится к текущей неделе, а не к следующей.
		{"2027-01-03T10:00:00+03:00", "2026-12-28", "2027-01-03"},
		// Понедельник 00:05 по Москве — это ещё воскресенье по UTC: важна зона.
		{"2026-10-12T00:05:00+03:00", "2026-10-12", "2026-10-18"},
	}
	for _, c := range cases {
		now, _ := time.Parse(time.RFC3339, c.now)
		mon, sun := WeekBounds(now, msk)
		if mon.Format(time.DateOnly) != c.mon || sun.Format(time.DateOnly) != c.sun {
			t.Errorf("%s: %s–%s, want %s–%s", c.now, mon.Format(time.DateOnly), sun.Format(time.DateOnly), c.mon, c.sun)
		}
	}
}
