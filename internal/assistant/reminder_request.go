package assistant

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"itmo-tg-ai/internal/timeutil"
)

const relativeTime = `через (?:(?P<amount>\S+) )?(?P<unit>минут[уы]?|час(?:а|ов)?)`

var relativeReminderPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^напомни(?:те)? (?:мне )?` + relativeTime + ` (?P<task>.+)$`),
	regexp.MustCompile(`(?i)^` + relativeTime + ` напомни(?:те)? (?:мне )?(?P<task>.+)$`),
	regexp.MustCompile(`(?i)^напомни(?:те)? (?:мне )?(?P<task>.+) ` + relativeTime + `[.!]?$`),
}

var dayReminderPattern = regexp.MustCompile(`(?i)^напомни(?:те)? (?:мне )?(сегодня|завтра|послезавтра) в ([0-9]{1,2}):([0-9]{2}) (.+)$`)

func explicitReminderArgs(text string, now time.Time, zone *time.Location) (json.RawMessage, bool) {
	text = strings.Join(strings.Fields(text), " ")
	match := dayReminderPattern.FindStringSubmatch(text)
	if match == nil {
		return relativeReminderArgs(text, now, zone)
	}
	hour, _ := strconv.Atoi(match[2])
	minute, _ := strconv.Atoi(match[3])
	if hour > 23 || minute > 59 {
		return nil, false
	}
	days := 0
	switch strings.ToLower(match[1]) {
	case "завтра":
		days = 1
	case "послезавтра":
		days = 2
	}
	day := now.In(zone)
	date := time.Date(day.Year(), day.Month(), day.Day()+days, 0, 0, 0, 0, time.UTC)
	candidates := timeutil.ResolveLocal(date.Year(), date.Month(), date.Day(), hour, minute, 0, zone)
	if len(candidates) != 1 {
		return nil, false
	}
	return reminderArgs(match[4], candidates[0])
}

// relativeReminderArgs handles common unambiguous forms without relying on a
// model to propose the tool call. All arguments still go through prepareReminder.
func relativeReminderArgs(text string, now time.Time, zone *time.Location) (json.RawMessage, bool) {
	for _, pattern := range relativeReminderPatterns {
		match := pattern.FindStringSubmatch(text)
		if match == nil {
			continue
		}
		amount, err := strconv.Atoi(match[pattern.SubexpIndex("amount")])
		if err != nil {
			switch strings.ToLower(match[pattern.SubexpIndex("amount")]) {
			case "", "один", "одну":
				amount = 1
			case "два", "две":
				amount = 2
			case "три":
				amount = 3
			case "четыре":
				amount = 4
			case "пять":
				amount = 5
			}
		}
		unit := time.Minute
		if strings.HasPrefix(strings.ToLower(match[pattern.SubexpIndex("unit")]), "час") {
			unit = time.Hour
		}
		if amount < 1 || int64(amount) > int64(time.Duration(1<<63-1)/unit) {
			return nil, false
		}
		at := now.Add(time.Duration(amount) * unit).In(zone)
		return reminderArgs(match[pattern.SubexpIndex("task")], at)
	}
	return nil, false
}

func reminderArgs(text string, at time.Time) (json.RawMessage, bool) {
	raw, err := json.Marshal(map[string]string{
		"text":      text,
		"remind_at": at.Format(time.RFC3339),
	})
	return raw, err == nil
}
