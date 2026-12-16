package config

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // The Alpine image may not contain the system zone database.
)

const defaultLectureZone = "Europe/Moscow"

type LectureTimeZones struct {
	Default string            `toml:"default"`
	Rooms   map[string]string `toml:"rooms"`
}

// Zone matches the exact stored lectures.room, falling back to the site zone.
func (z LectureTimeZones) Zone(room string) string {
	if zone := z.Rooms[room]; zone != "" {
		return zone
	}
	if z.Default != "" {
		return z.Default
	}
	return defaultLectureZone
}

func (z LectureTimeZones) validate() error {
	if err := validateTimeZone(z.Default); err != nil {
		return fmt.Errorf("lecture_time_zones.default: %w", err)
	}
	for room, zone := range z.Rooms {
		if strings.TrimSpace(room) == "" {
			return fmt.Errorf("lecture_time_zones.rooms: empty room")
		}
		if err := validateTimeZone(zone); err != nil {
			return fmt.Errorf("lecture_time_zones.rooms[%q]: %w", room, err)
		}
	}
	return nil
}

func validateTimeZone(zone string) error {
	// LoadLocation interprets "" as UTC and "Local" as the host's time zone.
	if zone == "" || zone == "Local" || zone == "localtime" {
		return fmt.Errorf("expected an IANA time zone, got %q", zone)
	}
	_, err := time.LoadLocation(zone)
	return err
}
