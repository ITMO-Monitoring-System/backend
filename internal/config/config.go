package config

import "time"

// Config описывает все параметры приложения.
type Config struct {
	App              AppConfig        `toml:"app"`
	HTTP             HTTPConfig       `toml:"http"`
	Postgres         PostgresConfig   `toml:"postgres"`
	Logger           LoggerConfig     `toml:"logger"`
	Rabbit           RabbitConfig     `toml:"rabbit"`
	JWT              JWTConfig        `toml:"jwt"`
	FaceUpload       FaceUploadConfig `toml:"face_upload"`
	LectureTimeZones LectureTimeZones `toml:"lecture_time_zones"`
}

// Keep three photos plus the multipart envelope below the gateway's 30 MiB limit.
const MaxFacePhotoMiB = 5

type FaceUploadConfig struct {
	MaxPhotoMiB int `toml:"max_photo_mib"`
}

func (c FaceUploadConfig) PhotoLimitMiB() int {
	if c.MaxPhotoMiB > 0 && c.MaxPhotoMiB <= MaxFacePhotoMiB {
		return c.MaxPhotoMiB
	}
	return MaxFacePhotoMiB
}

type JWTConfig struct {
	Secret string        `toml:"secret"`
	TTL    time.Duration `toml:"ttl"`
}

type RabbitConfig struct {
	AMPQURL string `toml:"ampq_url"`
}

// AppConfig общие сведения о приложении (имя, окружение).
type AppConfig struct {
	Name        string `toml:"name"`
	Environment string `toml:"environment"` // dev / prod / test
}

// HTTPConfig настройки HTTP-сервера.
type HTTPConfig struct {
	Host string `toml:"host"` // "0.0.0.0"
	Port int    `toml:"port"` // 8080
}

// PostgresConfig параметры подключения к БД.
type PostgresConfig struct {
	Host     string `toml:"host"`
	Port     int    `toml:"port"`
	User     string `toml:"user"`
	Password string `toml:"password"`
	Database string `toml:"database"`
	SSLMode  string `toml:"sslmode"` // disable / require
	// MaxConns — верхняя граница для pgxpool. По умолчанию (0) pgxpool ставит 4*NumCPU,
	// что мало под нагрузкой WS-консьюмера + параллельных HTTP-запросов.
	MaxConns int32 `toml:"max_conns"`
}

// LoggerConfig параметры логгера.
type LoggerConfig struct {
	Level string `toml:"level"` // debug / info / warn / error
}
