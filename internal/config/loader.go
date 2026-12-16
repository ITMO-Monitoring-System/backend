package config

import (
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

func Load(path string) (*Config, error) {
	_, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("config file not found: %w", err)
	}

	var cfg Config
	cfg.LectureTimeZones.Default = defaultLectureZone
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}
	if err := cfg.LectureTimeZones.validate(); err != nil {
		return nil, err
	}
	if cfg.FaceUpload.MaxPhotoMiB < 0 || cfg.FaceUpload.MaxPhotoMiB > MaxFacePhotoMiB {
		return nil, fmt.Errorf("face_upload.max_photo_mib must be between 0 and %d (0 uses the default)", MaxFacePhotoMiB)
	}

	return &cfg, nil
}
