// Package timeutil — работа с часовыми поясами IANA, локальным временем и неделями.
//
// База часовых поясов встроена в бинарник (time/tzdata), поэтому результат
// одинаков на Linux, macOS и Windows и не зависит от системной базы зон.
package timeutil

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // встроенная база IANA: не зависим от /usr/share/zoneinfo
)

// ErrUnknownZone — имя не найдено в базе IANA (или это не имя зоны вовсе).
var ErrUnknownZone = errors.New("неизвестный часовой пояс")

// LoadZone проверяет имя зоны IANA, например "Europe/Moscow".
// "Local" и пустая строка отклоняются: они зависят от настроек сервера,
// а смещения вида "+03:00" не являются именами зон.
func LoadZone(name string) (*time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "Local" || strings.ContainsAny(name, " +") || strings.HasPrefix(name, "-") {
		return nil, ErrUnknownZone
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, ErrUnknownZone
	}
	return loc, nil
}

// LocalProblem — почему локальное время нельзя однозначно перевести в момент.
type LocalProblem string

const (
	LocalOK          LocalProblem = ""
	LocalNonexistent LocalProblem = "nonexistent" // часы перевели вперёд: такого времени нет
	LocalAmbiguous   LocalProblem = "ambiguous"   // часы перевели назад: время было дважды
)

// ResolveLocal переводит «настенное» время (год…секунда) в зоне loc в момент времени.
// Возвращает все подходящие моменты: 0 — время не существует, 2 — неоднозначно.
// time.Date в таких случаях молча выбирает один вариант, поэтому проверяем сами.
func ResolveLocal(y int, mo time.Month, d, h, mi, s int, loc *time.Location) []time.Time {
	wall := time.Date(y, mo, d, h, mi, s, 0, time.UTC)
	seen := map[int64]bool{}
	var out []time.Time
	// Смещения зоны за сутки до и после покрывают любой переход.
	for _, probe := range []time.Time{wall.Add(-36 * time.Hour), wall.Add(36 * time.Hour), wall} {
		_, off := probe.In(loc).Zone()
		cand := wall.Add(-time.Duration(off) * time.Second).In(loc)
		// Кандидат подходит, если в зоне он показывает те же «часы на стене».
		if sameWall(cand, wall) && !seen[cand.Unix()] {
			seen[cand.Unix()] = true
			out = append(out, cand)
		}
	}
	if len(out) == 2 && out[0].After(out[1]) {
		out[0], out[1] = out[1], out[0]
	}
	return out
}

func sameWall(t, wall time.Time) bool {
	return t.Year() == wall.Year() && t.Month() == wall.Month() && t.Day() == wall.Day() &&
		t.Hour() == wall.Hour() && t.Minute() == wall.Minute() && t.Second() == wall.Second()
}

// ZonedTimeError — время с явным смещением не согласуется с зоной пользователя.
type ZonedTimeError struct {
	Problem LocalProblem // nonexistent / ambiguous, либо "" при несовпадении смещения
	Msg     string
}

func (e *ZonedTimeError) Error() string { return e.Msg }

// ParseInZone разбирает RFC 3339 со смещением ("2026-10-13T18:30:00+03:00") и проверяет,
// что это время пользователя в зоне loc:
//   - смещение обязательно (строка без зоны отклоняется);
//   - «настенное» время должно существовать и быть однозначным в loc;
//   - смещение должно совпадать со смещением loc в этот момент.
//
// Так модель не может «подставить» другую зону, а переходы на летнее время
// не разрешаются молча.
func ParseInZone(raw string, loc *time.Location) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, &ZonedTimeError{Msg: "время должно быть в формате ISO 8601 с часовым поясом, например 2026-10-13T18:30:00+03:00"}
	}
	cands := ResolveLocal(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), loc)
	switch len(cands) {
	case 0:
		return time.Time{}, &ZonedTimeError{Problem: LocalNonexistent,
			Msg: fmt.Sprintf("время %s не существует в зоне %s (перевод часов)", t.Format("02.01.2006 15:04"), loc)}
	case 2:
		return time.Time{}, &ZonedTimeError{Problem: LocalAmbiguous,
			Msg: fmt.Sprintf("время %s в зоне %s встречается дважды (перевод часов)", t.Format("02.01.2006 15:04"), loc)}
	}
	if !cands[0].Equal(t) {
		return time.Time{}, &ZonedTimeError{Msg: fmt.Sprintf("смещение %s не соответствует зоне %s", t.Format("-07:00"), loc)}
	}
	return cands[0], nil
}

// ParseDate разбирает дату YYYY-MM-DD и отклоняет несуществующие (2026-02-30).
func ParseDate(raw string) (time.Time, error) {
	d, err := time.Parse(time.DateOnly, raw)
	if err != nil || d.Format(time.DateOnly) != raw {
		return time.Time{}, fmt.Errorf("дата должна быть в формате YYYY-MM-DD")
	}
	return d, nil
}

// WeekBounds возвращает понедельник и воскресенье недели, содержащей now в зоне loc.
// Даты возвращаются как полночь по UTC (только календарная дата важна).
func WeekBounds(now time.Time, loc *time.Location) (monday, sunday time.Time) {
	local := now.In(loc)
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	// Weekday: воскресенье = 0, поэтому сдвиг до понедельника = (wd+6)%7.
	offset := (int(day.Weekday()) + 6) % 7
	monday = day.AddDate(0, 0, -offset)
	return monday, monday.AddDate(0, 0, 6)
}
