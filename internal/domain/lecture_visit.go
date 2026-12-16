package domain

import (
	"errors"
	"time"
)

type LectureVisit struct {
	LectureID     int64
	UserID        string
	Date          time.Time
	RunID         string
	RequestID     string
	InvalidResult bool
}

// ErrInvalidObservationRun is a delivery that cannot be assigned to a lecture run.
var ErrInvalidObservationRun = errors.New("invalid observation run")

type RecordedObservation struct {
	RequestID       string
	AttendanceID    int64
	RunID           string
	ObservedAt      time.Time
	LastSeenAt      time.Time
	User            User
	Duplicate       bool
	RejectionReason string
}

// ObservationOutcome is the durable result of one v1 delivery. Pending means
// the consumer must keep its original delivery unacknowledged.
type ObservationOutcome struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}
