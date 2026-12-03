package domain

import (
	"errors"
	"time"
)

type LectureVisit struct {
	LectureID int64
	UserID    string
	Date      time.Time
	RunID     string
	RequestID string
}

// ErrInvalidObservationRun is a delivery that cannot be assigned to a lecture run.
var ErrInvalidObservationRun = errors.New("invalid observation run")

type RecordedObservation struct {
	AttendanceID int64
	RunID        string
	ObservedAt   time.Time
	LastSeenAt   time.Time
	User         User
	Duplicate    bool
}
