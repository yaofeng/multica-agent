package web

import (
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
