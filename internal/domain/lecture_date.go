package domain

import "time"

// ParseLectureDate distinguishes a local calendar label from an absolute instant.
func ParseLectureDate(raw string) (time.Time, bool, error) {
	if len(raw) == len(time.DateOnly) {
		d, err := time.Parse(time.DateOnly, raw)
		return d, true, err
	}
	d, err := time.Parse(time.RFC3339, raw)
	return d, false, err
}
