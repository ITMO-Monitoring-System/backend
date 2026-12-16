package lecture

type StartLectureRequest struct {
	LectureID    int64  `json:"lecture_id"`
	RunID        string `json:"run_id"`
	Queue        string `json:"queue"`
	DrainVersion int    `json:"drain_version"`
}

type StopLectureRequest struct {
	LectureID int64  `json:"lecture_id"`
	RunID     string `json:"run_id"`
}
