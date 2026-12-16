package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func loadZoneConfig(t *testing.T, data string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestLectureTimeZones(t *testing.T) {
	legacy, err := loadZoneConfig(t, "[http]\nport = 8080")
	if err != nil {
		t.Fatal(err)
	}
	for _, zones := range []LectureTimeZones{{}, legacy.LectureTimeZones} {
		if got := zones.Zone(""); got != "Europe/Moscow" {
			t.Errorf("default zone = %q", got)
		}
	}

	cfg, err := loadZoneConfig(t, `
		[lecture_time_zones]
		default = "Asia/Yekaterinburg"
		[lecture_time_zones.rooms]
		"Тест 1" = "Europe/Moscow"
	`)
	if err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 12, 16, 21, 5, 47, 0, time.UTC)
	for _, tc := range []struct{ room, zone, local string }{
		{"Тест 1", "Europe/Moscow", "2026-12-17 00:05"},
		{"тест 1", "Asia/Yekaterinburg", "2026-12-17 02:05"},
		{"", "Asia/Yekaterinburg", "2026-12-17 02:05"},
	} {
		zone := cfg.LectureTimeZones.Zone(tc.room)
		if zone != tc.zone {
			t.Errorf("Zone(%q) = %q, want %q", tc.room, zone, tc.zone)
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := observed.In(loc).Format("2006-01-02 15:04"); got != tc.local {
			t.Errorf("time in %q = %s, want %s", zone, got, tc.local)
		}
	}
}

func TestLoadRejectsInvalidLectureTimeZones(t *testing.T) {
	for _, setting := range []string{
		`default = ""`,
		`default = "Local"`,
		`default = "Unknown/Zone"`,
		`rooms.test = ""`,
		`rooms.test = "UTC+3"`,
		`rooms." " = "UTC"`,
	} {
		if _, err := loadZoneConfig(t, "[lecture_time_zones]\n"+setting); err == nil {
			t.Errorf("accepted %s", setting)
		}
	}
}
