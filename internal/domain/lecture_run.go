package domain

import (
	"errors"
	"time"
)

var ErrLectureRunning = errors.New("сначала остановите лекцию")
var ErrLectureRunFinished = errors.New("lecture run is already finished")
var ErrLectureDrainPending = errors.New("lecture drain is pending")
var ErrLectureDrainAborted = errors.New("lecture drain was aborted")
var ErrLectureDrainQueue = errors.New("lecture drain queue does not match")
var ErrLectureDrainAmbiguous = errors.New("multiple active lecture drains")

type LectureRun struct {
	LectureID   int64
	RunID       string
	StartedAt   time.Time
	Interrupted bool
	DrainQueue  string
}

// DrainSnapshot is read atomically. A finished run still owns the lecture until
// tracking confirms that both the queue and archive have been closed.
type DrainSnapshot struct {
	LectureID      int64   `json:"lecture_id"`
	RunID          *string `json:"run_id"`
	State          string  `json:"state"`
	CleanupPending bool    `json:"cleanup_pending"`
	Version        int     `json:"drain_version"`
}
