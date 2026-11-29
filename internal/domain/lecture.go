package domain

import (
	"errors"
	"time"
)

const DefaultLectureDurationMinutes = 90
const MaxLectureDurationMinutes = 1440

var ErrLectureNotFound = errors.New("лекция не найдена")
var ErrLectureHasAttendance = errors.New("лекцию нельзя удалить: по ней уже есть отметки посещаемости")
var ErrLectureRoomOccupied = errors.New("в это время в аудитории уже запланирована другая лекция")

type Lecture struct {
	ID        int64
	Date      time.Time
	SubjectID int64
	TeacherID string
}

type LectureSchedule struct {
	Lecture
	GroupIDs        []string
	DurationMinutes *int
	Room            *string
	Camera          *string
}

type LectureCatalogItem struct {
	ID              int64
	Date            time.Time
	SubjectID       int64
	TeacherID       string
	GroupIDs        []string
	SubjectName     string
	DepartmentIDs   []int64
	DepartmentCodes []string
	Status          string
	DurationMinutes int
	Room            string
	Camera          string
	HasAttendance   bool
}
