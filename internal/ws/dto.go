package ws

import "time"

type UserResponse struct {
	ISU        string  `json:"isu"`
	Name       string  `json:"name"`
	LastName   string  `json:"last_name"`
	Patronymic *string `json:"patronymic"`
}

type UserVisitsLectureResponse struct {
	RequestID       string       `json:"request_id"`
	AttendanceID    int64        `json:"attendance_id"`
	Duplicate       bool         `json:"-"`
	RejectionReason string       `json:"-"`
	User            UserResponse `json:"user"`
	LectureID       int64        `json:"lecture_id"`
	RunID           string       `json:"run_id,omitempty"`
	ObservedAt      time.Time    `json:"observed_at"`
	LastSeenAt      time.Time    `json:"last_seen_at"`
	Group           *string      `json:"group"`
}
