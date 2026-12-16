package postgres

import (
	"github.com/jackc/pgx/v5"
	"monitoring_backend/internal/config"
)

// Match LectureTimeZones.Zone when applying calendar filters before pagination.
const lectureZoneSQL = `COALESCE(@rooms::jsonb ->> l.room, @site::text)`

func zoneArgs(zones config.LectureTimeZones) pgx.NamedArgs {
	return pgx.NamedArgs{"rooms": zones.Rooms, "site": zones.Zone("")}
}
