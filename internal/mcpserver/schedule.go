package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"itmo-tg-ai/internal/timeutil"
)

// Lesson — одно занятие. Тот же формат в get_schedule и в ресурсе недели.
type Lesson struct {
	Start    string `json:"start" jsonschema:"время начала HH:MM"`
	End      string `json:"end" jsonschema:"время окончания HH:MM"`
	Title    string `json:"title" jsonschema:"название занятия"`
	Location string `json:"location" jsonschema:"аудитория или ссылка"`
}

// Schedule — обезличенное расписание из файла, путь к которому задан конфигурацией.
type Schedule struct {
	Location *time.Location
	byDate   map[string][]Lesson
}

// scheduleFile — формат data/schedule.json.
type scheduleFile struct {
	Timezone string `json:"timezone"`
	Lessons  []struct {
		Date string `json:"date"`
		Lesson
	} `json:"lessons"`
}

// LoadSchedule читает и проверяет файл целиком при запуске сервера:
// ошибка в данных обнаружится сразу, а не на запросе пользователя.
func LoadSchedule(path string) (*Schedule, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("расписание: не удалось прочитать %s", path)
	}
	return ParseSchedule(raw)
}

// ParseSchedule разбирает содержимое файла расписания.
func ParseSchedule(raw []byte) (*Schedule, error) {
	var f scheduleFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("расписание: некорректный JSON: %w", err)
	}
	loc, err := timeutil.LoadZone(f.Timezone)
	if err != nil {
		return nil, fmt.Errorf("расписание: timezone %q не является зоной IANA", f.Timezone)
	}
	s := &Schedule{Location: loc, byDate: map[string][]Lesson{}}
	for i, l := range f.Lessons {
		if _, err := timeutil.ParseDate(l.Date); err != nil {
			return nil, fmt.Errorf("расписание: занятие %d: %v", i+1, err)
		}
		start, err1 := time.Parse("15:04", l.Start)
		end, err2 := time.Parse("15:04", l.End)
		if err1 != nil || err2 != nil || !end.After(start) || l.Title == "" {
			return nil, fmt.Errorf("расписание: занятие %d: нужны title и start < end в формате HH:MM", i+1)
		}
		s.byDate[l.Date] = append(s.byDate[l.Date], l.Lesson)
	}
	for _, ls := range s.byDate {
		sort.Slice(ls, func(i, j int) bool { return ls[i].Start < ls[j].Start })
	}
	return s, nil
}

// Lessons — занятия на дату. Пустой (не nil) список — занятий нет.
func (s *Schedule) Lessons(date string) []Lesson {
	return append([]Lesson{}, s.byDate[date]...)
}

// Day — занятия одного дня в ресурсе недели.
type Day struct {
	Date    string   `json:"date"`
	Lessons []Lesson `json:"lessons"`
}

// Week — расписание недели пн–вс, содержащей now (в зоне расписания).
type Week struct {
	WeekStart string `json:"week_start"`
	WeekEnd   string `json:"week_end"`
	Timezone  string `json:"timezone"`
	Days      []Day  `json:"days"`
}

// CurrentWeek строит неделю для момента now. Часы передаются параметром,
// поэтому границы месяца и года проверяются в тестах без изменения системного времени.
func (s *Schedule) CurrentWeek(now time.Time) Week {
	mon, sun := timeutil.WeekBounds(now, s.Location)
	w := Week{WeekStart: mon.Format(time.DateOnly), WeekEnd: sun.Format(time.DateOnly), Timezone: s.Location.String()}
	for d := mon; !d.After(sun); d = d.AddDate(0, 0, 1) {
		date := d.Format(time.DateOnly)
		w.Days = append(w.Days, Day{Date: date, Lessons: s.Lessons(date)})
	}
	return w
}
