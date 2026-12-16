package visits

import "time"

const DefaultGapSeconds = 900

type Snapshot struct {
	ServerNow  time.Time `json:"server_now" format:"date-time"`
	GapSeconds int       `json:"gap_seconds" example:"900"`
}

// LectureAssessment is also safe to return for the student's own history.
type LectureAssessment struct {
	DurationMinutes  int      `json:"duration_minutes"`
	TimeZone         string   `json:"time_zone" example:"Europe/Moscow"`
	State            string   `json:"state" enums:"scheduled,running,stopping,completed,interrupted"`
	ActualDurationUS *int64   `json:"actual_duration_us" extensions:"x-nullable"`
	Assessment       string   `json:"assessment" enums:"not_started,provisional,incomplete,final"`
	Issues           []string `json:"issues"`
}

type TeacherAssessment struct {
	LectureAssessment
	InterruptedCount   int   `json:"interrupted_count"`
	RejectedCount      int   `json:"rejected_count"`
	OutsideCount       int   `json:"outside_count"`
	OutsideBoundsCount int64 `json:"outside_bounds_count,omitempty"`
}

type Measurements struct {
	PresentUS      int64      `json:"present_us"`
	PresentSeconds int64      `json:"present_seconds"`
	DetectionCount int64      `json:"detection_count"`
	LastSeenAt     *time.Time `json:"last_seen_at" format:"date-time" extensions:"x-nullable"`
}

type SubjectDTO struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type GetVisitedSubjectsResponse struct {
	ISU      string       `json:"isu"`
	Subjects []SubjectDTO `json:"subjects"`
}

type PageMeta struct {
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
	Total    int `json:"total"`
}

type LectureAttendanceItem struct {
	LectureID  int64     `json:"lecture_id"`
	Date       time.Time `json:"date"`
	TeacherISU string    `json:"teacher_isu"`
	LectureAssessment
	Measurements
}

type GetStudentLecturesBySubjectResponse struct {
	SubjectID int64                   `json:"subject_id"`
	ISU       string                  `json:"isu"`
	Items     []LectureAttendanceItem `json:"items"`
	Meta      PageMeta                `json:"meta"`
	Snapshot
}

type TeacherLectureItem struct {
	LectureID int64     `json:"lecture_id"`
	Date      time.Time `json:"date"`
	TeacherAssessment
}

type GetTeacherLecturesResponse struct {
	SubjectID  int64                `json:"subject_id"`
	TeacherISU string               `json:"teacher_isu"`
	Items      []TeacherLectureItem `json:"items"`
	Meta       PageMeta             `json:"meta"`
	Snapshot
}

type GroupItem struct {
	GroupCode string `json:"group_code"`
}

type GetLectureGroupsResponse struct {
	LectureID int64       `json:"lecture_id"`
	Groups    []GroupItem `json:"groups"`
	TeacherAssessment
	Snapshot
}

type StudentOnLectureItem struct {
	ISU        string  `json:"isu"`
	FirstName  string  `json:"first_name"`
	LastName   string  `json:"last_name"`
	Patronymic *string `json:"patronymic"`
	Measurements
}

type GetLectureGroupStudentsResponse struct {
	LectureID int64                  `json:"lecture_id"`
	GroupCode string                 `json:"group_code"`
	Items     []StudentOnLectureItem `json:"items"`
	Meta      PageMeta               `json:"meta"`
	TeacherAssessment
	Snapshot
}

type GetTeacherSubjectsResponse struct {
	TeacherISU string       `json:"teacher_isu"`
	Subjects   []SubjectDTO `json:"subjects"`
}
