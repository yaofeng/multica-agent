package web

import (
	"strconv"
	"strings"
	"time"
)

// adminTimeParts is the template-ready display of a management-service
// timestamp. Display uses the service's local timezone and omits the year
// within the current service year; Title carries the full timestamp.
type adminTimeParts struct {
	Display  string
	Title    string
	Datetime string
}

func formatAdminTime(value string, now time.Time) adminTimeParts {
	value = strings.TrimSpace(value)
	if value == "" {
		return adminTimeParts{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		// Unparseable values from older state or synthetic inputs are shown
		// verbatim rather than replaced with a misleading time.
		return adminTimeParts{Display: value, Title: value}
	}
	if now.IsZero() {
		now = time.Now()
	}
	location := now.Location()
	local := parsed.In(location)
	displayLayout := "2006-01-02 15:04"
	if local.Year() == now.In(location).Year() {
		displayLayout = "01-02 15:04"
	}
	return adminTimeParts{
		Display:  local.Format(displayLayout),
		Title:    local.Format("2006-01-02 15:04:05 MST"),
		Datetime: local.Format(time.RFC3339),
	}
}

// parseSyncZoneOffset parses the compact zone label emitted by
// formatMagpieShortTime: "UTC", "UTC+8", "UTC-5" or "UTC+5:30".
func parseSyncZoneOffset(label string) (int, bool) {
	if label == "UTC" {
		return 0, true
	}
	if !strings.HasPrefix(label, "UTC") || len(label) == 3 {
		return 0, false
	}
	rest := label[3:]
	sign := 1
	if rest[0] == '+' {
		rest = rest[1:]
	} else if rest[0] == '-' {
		sign = -1
		rest = rest[1:]
	} else {
		return 0, false
	}
	if rest == "" {
		return 0, false
	}
	parts := strings.SplitN(rest, ":", 2)
	hours, err := strconv.Atoi(parts[0])
	if err != nil || hours < 0 || hours > 23 {
		return 0, false
	}
	minutes := 0
	if len(parts) == 2 {
		minutes, err = strconv.Atoi(parts[1])
		if err != nil || minutes < 0 || minutes > 59 {
			return 0, false
		}
	}
	return sign * (hours*3600 + minutes*60), true
}

func parseSyncTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, true
	}
	fields := strings.Fields(value)
	if len(fields) != 3 {
		return time.Time{}, false
	}
	stamp, err := time.ParseInLocation("2006-01-02 15:04", fields[0]+" "+fields[1], time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	offset, ok := parseSyncZoneOffset(fields[2])
	if !ok {
		return time.Time{}, false
	}
	zone := time.FixedZone(fields[2], offset)
	return time.Date(stamp.Year(), stamp.Month(), stamp.Day(), stamp.Hour(), stamp.Minute(), 0, 0, zone), true
}

// formatSyncTime renders sync timestamps in the service's container timezone
// as MM-DD HH:MM. Datetime remains machine-readable RFC3339.
func formatSyncTime(value string, now time.Time) adminTimeParts {
	value = strings.TrimSpace(value)
	if value == "" {
		return adminTimeParts{}
	}
	parsed, ok := parseSyncTime(value)
	if !ok {
		return adminTimeParts{Display: value, Title: value, Datetime: value}
	}
	if now.IsZero() {
		now = time.Now()
	}
	local := parsed.In(now.Location())
	return adminTimeParts{
		Display:  local.Format("01-02 15:04"),
		Title:    local.Format("2006-01-02 15:04:05 MST"),
		Datetime: local.Format(time.RFC3339),
	}
}
