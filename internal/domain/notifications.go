package domain

import "time"

type City struct {
	Name      string
	Country   string
	Region    string
	Latitude  float64
	Longitude float64
}

type NotificationSettings struct {
	ActorID, DestinationChatID int64
	Timezone                   string
	City                       *City
	BriefingEnabled            bool
}

type NotificationKind string

const (
	DailyBriefing    NotificationKind = "daily_briefing"
	ReminderDelivery NotificationKind = "reminder_delivery"
)

type NotificationJob struct {
	EventID, LeaseID, Body string
	Kind                   NotificationKind
	ActorID, ReminderID    int64
	DueAt, Deadline        time.Time
	Attempts               int
}
