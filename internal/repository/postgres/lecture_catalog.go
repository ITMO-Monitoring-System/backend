package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"monitoring_backend/internal/domain"
)

const lectureCatalogQuery = `
 SELECT c.id, c.date, c.subject_id, c.teacher_id, c.subject_name, c.group_ids,
        c.department_ids, c.department_codes, c.status, l.duration_minutes, l.room, l.camera,
        EXISTS (SELECT FROM visits.lectures_visiting v WHERE v.lecture_id = c.id), l.revision
 FROM universities_data.lecture_catalog c
 JOIN universities_data.lectures l USING (id)
`

func (r *lectureRepository) scanLecture(row pgx.CollectableRow) (domain.LectureCatalogItem, error) {
	var item domain.LectureCatalogItem
	err := row.Scan(
		&item.ID, &item.Date, &item.SubjectID, &item.TeacherID,
		&item.SubjectName, &item.GroupIDs, &item.DepartmentIDs, &item.DepartmentCodes,
		&item.Status, &item.DurationMinutes, &item.Room, &item.Camera, &item.HasAttendance, &item.Revision,
	)
	item.TimeZone = r.zones.Zone(item.Room)
	return item, err
}

func (r *lectureRepository) SaveSchedule(ctx context.Context, schedule domain.LectureSchedule) (domain.LectureCatalogItem, error) {
	var result domain.LectureCatalogItem
	// After waiting on a room lock, the overlap check must see the other booking's commit.
	err := pgx.BeginTxFunc(ctx, r.db, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// Use the same group-before-lecture lock order as group edits.
		if _, err := tx.Exec(ctx, `
			SELECT code FROM universities_data.groups
			WHERE code = ANY($1::text[]) ORDER BY code FOR KEY SHARE
		`, schedule.GroupIDs); err != nil {
			return err
		}
		id := schedule.ID
		settings := lectureSettings{duration: domain.DefaultLectureDurationMinutes}
		if id != 0 {
			var err error
			settings, err = lockOwnedLecture(ctx, tx, id, schedule.TeacherID)
			if err != nil {
				return err
			}
			if err := checkLectureStopped(ctx, tx, id); err != nil {
				return err
			}
			if schedule.ExpectedRevision != nil && settings.revision != *schedule.ExpectedRevision {
				return domain.ErrLectureChanged
			}
		}
		if schedule.DurationMinutes != nil {
			settings.duration = *schedule.DurationMinutes
		}
		if schedule.Room != nil {
			settings.room = *schedule.Room
		}
		if schedule.Camera != nil {
			settings.camera = *schedule.Camera
		}
		if settings.room != "" {
			if err := checkRoomAvailable(ctx, tx, id, schedule.Date, settings.duration, settings.room); err != nil {
				return err
			}
		}
		if id == 0 {
			err := tx.QueryRow(ctx, `INSERT INTO universities_data.lectures
                (date, subject_id, teacher_id, duration_minutes, room, camera)
                VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
				schedule.Date, schedule.SubjectID, schedule.TeacherID, settings.duration, settings.room, settings.camera).Scan(&id)
			if err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE universities_data.lectures
                SET date = $1, subject_id = $2, duration_minutes = $3, room = $4, camera = $5,
                    revision = revision + 1
                WHERE id = $6`, schedule.Date, schedule.SubjectID, settings.duration, settings.room, settings.camera, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM universities_data.lectures_groups WHERE lecture_id = $1`, id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO universities_data.lectures_groups (lecture_id, group_id)
            SELECT $1, unnest($2::text[])`, id, schedule.GroupIDs); err != nil {
			return err
		}
		var err error
		result, err = r.getLectureCatalogItem(ctx, tx, id)
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		switch pgErr.ConstraintName {
		case "lectures_subject_id_fkey":
			err = fmt.Errorf("%w: выбранный предмет больше недоступен", domain.ErrInvalidInput)
		case "lectures_groups_group_id_fkey":
			err = fmt.Errorf("%w: одна или несколько групп больше недоступны", domain.ErrInvalidInput)
		}
	}
	return result, err
}

func (r *lectureRepository) DeleteOwned(ctx context.Context, id int64, teacherID string) error {
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		if _, err := lockOwnedLecture(ctx, tx, id, teacherID); err != nil {
			return err
		}
		if err := checkLectureStopped(ctx, tx, id); err != nil {
			return err
		}
		var hasAttendance bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
            SELECT 1 FROM visits.lectures_visiting WHERE lecture_id = $1
        )`, id).Scan(&hasAttendance); err != nil {
			return err
		}
		if hasAttendance {
			return domain.ErrLectureHasAttendance
		}
		if _, err := tx.Exec(ctx, `DELETE FROM universities_data.lectures_groups WHERE lecture_id = $1`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM universities_data.lectures WHERE id = $1`, id)
		return err
	})
}

type lectureSettings struct {
	duration int
	room     string
	camera   string
	revision int64
}

func lockOwnedLecture(ctx context.Context, tx pgx.Tx, id int64, teacherID string) (lectureSettings, error) {
	// Run registration uses the same lock. It also blocks new attendance foreign-key references until commit.
	var settings lectureSettings
	err := tx.QueryRow(ctx, `SELECT duration_minutes, room, camera, revision FROM universities_data.lectures
        WHERE id = $1 AND teacher_id = $2 FOR UPDATE`, id, teacherID).
		Scan(&settings.duration, &settings.room, &settings.camera, &settings.revision)
	if errors.Is(err, pgx.ErrNoRows) {
		err = domain.ErrLectureNotFound
	}
	return settings, err
}

func checkLectureStopped(ctx context.Context, tx pgx.Tx, id int64) error {
	var running bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
        SELECT 1 FROM universities_data.lecture_runs WHERE lecture_id = $1 AND NOT finished
    )`, id).Scan(&running); err != nil {
		return err
	}
	if running {
		return domain.ErrLectureRunning
	}
	return nil
}

func checkRoomAvailable(ctx context.Context, tx pgx.Tx, id int64, start time.Time, duration int, room string) error {
	// Serialize concurrent bookings of the same room, including inserts without a lecture row yet.
	if _, err := tx.Exec(ctx, `
        SELECT pg_advisory_xact_lock(hashtextextended('lecture-room:' || lower($1::text COLLATE pg_catalog.pg_c_utf8), 0))
    `, room); err != nil {
		return err
	}
	end := start.Add(time.Duration(duration) * time.Minute)
	var occupied bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
        SELECT 1 FROM universities_data.lectures
        WHERE id <> $1 AND room <> ''
          AND lower(room COLLATE pg_catalog.pg_c_utf8) = lower($2::text COLLATE pg_catalog.pg_c_utf8)
          AND date < $3 AND date + duration_minutes * interval '1 minute' > $4
    )`, id, room, end, start).Scan(&occupied); err != nil {
		return err
	}
	if occupied {
		return domain.ErrLectureRoomOccupied
	}
	return nil
}

type lectureCatalogQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func (r *lectureRepository) getLectureCatalogItem(ctx context.Context, db lectureCatalogQuerier, id int64) (domain.LectureCatalogItem, error) {
	rows, err := db.Query(ctx, lectureCatalogQuery+"WHERE c.id = $1", id)
	if err != nil {
		return domain.LectureCatalogItem{}, err
	}
	item, err := pgx.CollectExactlyOneRow(rows, r.scanLecture)
	if errors.Is(err, pgx.ErrNoRows) {
		return item, domain.ErrLectureNotFound
	}
	return item, err
}

func (r *lectureRepository) GetCatalogItem(ctx context.Context, id int64) (domain.LectureCatalogItem, error) {
	return r.getLectureCatalogItem(ctx, r.db, id)
}

func (r *lectureRepository) listCatalog(ctx context.Context, predicate string, args ...any) ([]domain.LectureCatalogItem, error) {
	rows, err := r.db.Query(ctx, lectureCatalogQuery+"WHERE "+predicate+" ORDER BY c.date DESC, c.id DESC", args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, r.scanLecture)
}

func (r *lectureRepository) ListCatalogByTeacher(ctx context.Context, teacherID string, from, to *domain.LectureCatalogBound) ([]domain.LectureCatalogItem, error) {
	const localDay = `timezone(` + lectureZoneSQL + `, c.date)::date`
	args := zoneArgs(r.zones)
	args["teacher"] = teacherID
	predicate := "c.teacher_id = @teacher"
	if from != nil {
		args["from"] = from.Time
		if from.DateOnly {
			predicate += " AND " + localDay + " >= @from::date"
		} else {
			predicate += " AND c.date >= @from"
		}
	}
	if to != nil {
		args["to"] = to.Time
		if to.DateOnly {
			predicate += " AND " + localDay + " <= @to::date"
		} else {
			predicate += " AND c.date <= @to"
		}
	}
	return r.listCatalog(ctx, predicate, args)
}

func (r *lectureRepository) ListCatalogBySubject(ctx context.Context, subjectID int64, from, to time.Time) ([]domain.LectureCatalogItem, error) {
	return r.listCatalog(ctx, "c.subject_id = $1 AND c.date BETWEEN $2 AND $3", subjectID, from, to)
}

func (r *lectureRepository) ListCatalogByGroup(ctx context.Context, groupCode string, from, to time.Time) ([]domain.LectureCatalogItem, error) {
	return r.listCatalog(ctx, `c.id IN (SELECT lecture_id FROM universities_data.lectures_groups WHERE group_id = $1)
        AND c.date BETWEEN $2 AND $3`, groupCode, from, to)
}
