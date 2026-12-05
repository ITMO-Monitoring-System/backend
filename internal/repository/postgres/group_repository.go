package postgres

import (
	"context"
	"errors"
	"monitoring_backend/internal/domain"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type groupRepository struct {
	db *pgxpool.Pool
}

func NewGroupRepository(db *pgxpool.Pool) GroupRepository {
	return &groupRepository{db: db}
}

const groupWithStudentCount = `
        SELECT g.code, g.department_id, (
            SELECT count(*) FROM universities_data.students_groups AS sg WHERE sg.group_code = g.code
        )
        FROM universities_data.groups AS g
    `

func (r *groupRepository) GetByCode(ctx context.Context, code string) (domain.Group, error) {
	var group domain.Group
	err := r.db.QueryRow(ctx, groupWithStudentCount+`WHERE g.code = $1`, code).Scan(
		&group.Code,
		&group.DepartmentID,
		&group.StudentCount,
	)

	if errors.Is(err, pgx.ErrNoRows) {
		return group, domain.ErrGroupNotFound
	}

	if err != nil {
		return group, err
	}

	return group, nil
}

func (r *groupRepository) ListByDepartment(ctx context.Context, departmentID int64) ([]domain.Group, error) {
	rows, err := r.db.Query(ctx, groupWithStudentCount+`WHERE g.department_id = $1 ORDER BY g.code`, departmentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var groups []domain.Group
	for rows.Next() {
		var group domain.Group
		if err := rows.Scan(&group.Code, &group.DepartmentID, &group.StudentCount); err != nil {
			return nil, err
		}
		groups = append(groups, group)
	}

	return groups, rows.Err()
}

func (r *groupRepository) Create(ctx context.Context, g domain.Group) (domain.Group, error) {
	query := `
		INSERT INTO universities_data.groups (code, department_id)
		VALUES ($1, $2)
		RETURNING code, department_id
	`
	var group domain.Group
	err := r.db.QueryRow(ctx, query, g.Code, g.DepartmentID).Scan(
		&group.Code, &group.DepartmentID,
	)
	return group, err
}

func (r *groupRepository) CreateMany(ctx context.Context, departmentID int64, codes []string) ([]domain.Group, error) {
	var created []domain.Group
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		// Keep the selected department in place until the inserts commit.
		err := tx.QueryRow(ctx, `
			SELECT id FROM universities_data.departments WHERE id = $1 FOR KEY SHARE
		`, departmentID).Scan(&departmentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrorDepartmentNotFound
		}
		if err != nil {
			return err
		}

		// Insert in code order so overlapping batches acquire locks consistently.
		rows, err := tx.Query(ctx, `
			INSERT INTO universities_data.groups (code, department_id)
			SELECT code, $1 FROM unnest($2::text[]) AS requested(code)
			ORDER BY code
			ON CONFLICT (code) DO NOTHING
			RETURNING code, department_id
		`, departmentID, codes)
		if err != nil {
			return err
		}
		created, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Group, error) {
			var group domain.Group
			err := row.Scan(&group.Code, &group.DepartmentID)
			return group, err
		})
		return err
	})
	return created, err
}

func (r *groupRepository) Delete(ctx context.Context, code string) error {
	_, err := r.db.Exec(ctx, `DELETE FROM universities_data.groups WHERE code = $1`, code)
	return err
}

func (r *groupRepository) Update(ctx context.Context, currentCode string, updated domain.Group) (domain.Group, error) {
	var group domain.Group
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, `
			UPDATE universities_data.groups
			SET code = $2, department_id = $3
			WHERE code = $1
		`, currentCode, updated.Code, updated.DepartmentID)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return domain.ErrGroupNotFound
		}
		return tx.QueryRow(ctx, groupWithStudentCount+`WHERE g.code = $1`, updated.Code).
			Scan(&group.Code, &group.DepartmentID, &group.StudentCount)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505" && pgErr.ConstraintName == "groups_pkey":
			return domain.Group{}, domain.ErrGroupCodeTaken
		case pgErr.Code == "23503" && pgErr.ConstraintName == "groups_department_id_fkey":
			return domain.Group{}, domain.ErrorDepartmentNotFound
		}
	}
	return group, err
}
