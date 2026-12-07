package postgres

import (
	"context"
	"errors"
	"fmt"
	"monitoring_backend/internal/domain"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type userRepository struct {
	db *pgxpool.Pool
}

func NewUserRepository(db *pgxpool.Pool) *userRepository {
	return &userRepository{
		db: db,
	}
}

func (u *userRepository) Create(ctx context.Context, user *domain.User) error {
	tx, err := u.db.Begin(ctx)
	if err != nil {
		return err
	}

	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
		} else if err != nil {
			_ = tx.Rollback(ctx)
		} else {
			err = tx.Commit(ctx)
		}
	}()

	const insertQuery = `
    INSERT INTO cores.users (isu, first_name, last_name, patronymic) VALUES ($1, $2, $3, $4)
  `

	_, err = tx.Exec(ctx, insertQuery, user.ISU, user.FirstName, user.LastName, user.Patronymic)
	if err != nil {
		return err
	}

	return nil
}

// CreateWithAccess commits the account only when credentials, roles and group are all valid.
func (u *userRepository) CreateWithAccess(ctx context.Context, user domain.User, passwordHash string, departmentID *int64) error {
	tx, err := u.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if user.GroupCode != nil {
		var actualDepartment int64
		err := tx.QueryRow(ctx, `SELECT department_id FROM universities_data.groups WHERE code = $1 FOR SHARE`, *user.GroupCode).Scan(&actualDepartment)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrGroupNotFound
		}
		if err != nil {
			return err
		}
		if departmentID == nil || actualDepartment != *departmentID {
			return fmt.Errorf("%w: Группа не принадлежит выбранному направлению", domain.ErrInvalidInput)
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO cores.users (isu, first_name, last_name, patronymic) VALUES ($1, $2, $3, $4)`, user.ISU, user.FirstName, user.LastName, user.Patronymic); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO cores.users_passwords (isu, password) VALUES ($1, $2)`, user.ISU, passwordHash); err != nil {
		return err
	}
	for _, role := range user.Roles {
		if _, err = tx.Exec(ctx, `INSERT INTO cores.users_roles (isu, role) VALUES ($1, $2)`, user.ISU, role); err != nil {
			return err
		}
	}
	if user.GroupCode != nil {
		if _, err = tx.Exec(ctx, `INSERT INTO universities_data.students_groups (user_id, group_code) VALUES ($1, $2)`, user.ISU, *user.GroupCode); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (u *userRepository) AddFaceEmbeddings(ctx context.Context, user *domain.UserFaces) error {
	const upsertAll = `
		INSERT INTO cores.face_images (student_id,
			left_face, left_face_embedding,
			right_face, right_face_embedding,
			full_face, full_face_embedding,
			updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now())
		ON CONFLICT (student_id) DO UPDATE SET
			left_face            = EXCLUDED.left_face,
			left_face_embedding  = EXCLUDED.left_face_embedding,
			right_face           = EXCLUDED.right_face,
			right_face_embedding = EXCLUDED.right_face_embedding,
			full_face            = EXCLUDED.full_face,
			full_face_embedding  = EXCLUDED.full_face_embedding,
			updated_at           = now();
	`
	const replaceSelected = `
		UPDATE cores.face_images SET
			left_face = COALESCE($2, left_face),
			left_face_embedding = COALESCE($3, left_face_embedding),
			right_face = COALESCE($4, right_face),
			right_face_embedding = COALESCE($5, right_face_embedding),
			full_face = COALESCE($6, full_face),
			full_face_embedding = COALESCE($7, full_face_embedding),
			updated_at = now()
		WHERE student_id = $1
	`
	return pgx.BeginFunc(ctx, u.db, func(tx pgx.Tx) error {
		// Revocation updates these rows before deleting images. Hold the lock
		// through the write so uploads cannot restore photos after revocation.
		var consentID int64
		err := tx.QueryRow(ctx, `
			SELECT id FROM cores.user_consents
			WHERE isu = $1 AND consent_type = $2 AND revoked_at IS NULL
			ORDER BY id LIMIT 1 FOR SHARE
		`, user.User.ISU, domain.ConsentBiometric).Scan(&consentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrBiometricConsentRequired
		}
		if err != nil {
			return err
		}

		query := upsertAll
		if user.LeftFace == nil || user.RightFace == nil || user.CenterFace == nil {
			query = replaceSelected
		}
		result, err := tx.Exec(ctx, query, user.User.ISU,
			user.LeftFace, user.LeftFaceEmbedding,
			user.RightFace, user.RightFaceEmbedding,
			user.CenterFace, user.CenterFaceEmbedding,
		)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return domain.ErrFaceImageNotFound
		}
		return nil
	})
}

func (u *userRepository) GetByISU(ctx context.Context, isu string) (*domain.User, error) {
	var user domain.User

	const selectQuery = `
		SELECT 
			u.isu,
			u.first_name,
			u.last_name,
			u.patronymic
		FROM cores.users u
		WHERE isu = $1
		LIMIT 1;
	`
	err := u.db.QueryRow(ctx, selectQuery, isu).Scan(&user.ISU, &user.FirstName, &user.LastName, &user.Patronymic)
	if err != nil {
		return nil, err
	}

	const selectRolesQuery = `
	SELECT 
		r.role
	FROM cores.users_roles r
	WHERE r.isu = $1;
	`

	var roles []string

	rows, err := u.db.Query(ctx, selectRolesQuery, isu)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var role string
		err := rows.Scan(&role)
		if err != nil {
			return nil, err
		}
		roles = append(roles, strings.ToLower(role))
	}

	user.Roles = roles

	return &user, nil
}

func (u *userRepository) GetUserProfile(ctx context.Context, isu string) (domain.UserProfile, error) {
	var profile domain.UserProfile
	err := u.db.QueryRow(ctx, `
		SELECT u.isu, u.first_name, u.last_name, u.patronymic, sg.group_code, d.name,
		       ARRAY(SELECT r.role FROM cores.users_roles r WHERE r.isu = u.isu ORDER BY r.role)
		FROM cores.users u
		LEFT JOIN universities_data.students_groups sg ON sg.user_id = u.isu
		LEFT JOIN universities_data.groups g ON g.code = sg.group_code
		LEFT JOIN universities_data.departments d ON d.id = g.department_id
		WHERE u.isu = $1
	`, isu).Scan(&profile.ISU, &profile.FirstName, &profile.LastName, &profile.Patronymic,
		&profile.GroupCode, &profile.DepartmentName, &profile.Roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.UserProfile{}, domain.ErrUserNotFound
	}
	return profile, err
}

func (u *userRepository) GetUserPassword(ctx context.Context, isu string) (string, error) {
	const selectQuery = `
		SELECT
			u.password
		FROM cores.users_passwords u
		WHERE u.isu = $1;
	`
	var password string

	err := u.db.QueryRow(ctx, selectQuery, isu).Scan(&password)
	if err != nil {
		return "", err
	}

	return password, nil
}

func (u *userRepository) UpdateProfile(ctx context.Context, user domain.User, replacePatronymic bool) (domain.User, error) {
	err := u.db.QueryRow(ctx, `
		UPDATE cores.users
		SET first_name = $2,
		    last_name = $3,
		    patronymic = CASE WHEN $5 THEN $4 ELSE patronymic END
		WHERE isu = $1
		RETURNING first_name, last_name, patronymic
	`, user.ISU, user.FirstName, user.LastName, user.Patronymic, replacePatronymic).
		Scan(&user.FirstName, &user.LastName, &user.Patronymic)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.User{}, domain.ErrUserNotFound
	}
	return user, err
}

func (u *userRepository) Delete(ctx context.Context, isu string) error {
	tx, err := u.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize the check and deletion across the single and bulk endpoints.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('user-admin-delete', 0))`); err != nil {
		return err
	}
	// The row lock also orders this deletion against new role assignments.
	var lockedISU string
	err = tx.QueryRow(ctx, `SELECT isu FROM cores.users WHERE isu = $1 FOR UPDATE`, isu).Scan(&lockedISU)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrUserNotFound
	}
	if err != nil {
		return err
	}
	var lastAdmin bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM cores.users_roles WHERE isu = $1 AND lower(role) = 'admin')
		   AND NOT EXISTS (SELECT 1 FROM cores.users_roles WHERE isu <> $1 AND lower(role) = 'admin')
	`, isu).Scan(&lastAdmin)
	if err != nil {
		return err
	}
	if lastAdmin {
		return domain.ErrDeleteLastAdmin
	}

	childDeletes := []string{
		`DELETE FROM visits.lectures_visiting   WHERE user_id    = $1`,
		`DELETE FROM visits.practices_visiting  WHERE user_id    = $1`,
		`DELETE FROM universities_data.students_groups WHERE user_id = $1`,
		`DELETE FROM cores.face_images          WHERE student_id = $1`,
		`DELETE FROM cores.users_roles          WHERE isu        = $1`,
		`DELETE FROM cores.users_passwords      WHERE isu        = $1`,
	}
	for _, q := range childDeletes {
		if _, err := tx.Exec(ctx, q, isu); err != nil {
			return err
		}
	}

	tag, err := tx.Exec(ctx, `DELETE FROM cores.users WHERE isu = $1`, isu)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return domain.ErrUserHasLectures
		}
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrUserNotFound
	}

	return tx.Commit(ctx)
}

// Only fixed sort expressions and directions are interpolated into the list query.
var userListSortColumns = map[string]string{
	"first_name": "u.first_name",
	"last_name":  "u.last_name",
}

func (u *userRepository) List(ctx context.Context, filter UserListFilter) ([]domain.User, int, error) {
	column, ok := userListSortColumns[filter.SortBy]
	if !ok {
		column = userListSortColumns["last_name"]
	}
	direction := "ASC"
	if filter.SortDesc {
		direction = "DESC"
	}
	orderBy := fmt.Sprintf("%s %s NULLS LAST, u.isu", column, direction)
	if filter.SortBy == "isu" {
		// Compare digit strings by their significant lengths and then by value.
		// This preserves leading zeros in the response and avoids integer overflow.
		orderBy = fmt.Sprintf(`
			CASE WHEN u.isu ~ '^[0-9]+$' THEN length(ltrim(u.isu, '0')) END %[1]s NULLS LAST,
			CASE WHEN u.isu ~ '^[0-9]+$' THEN ltrim(u.isu, '0') END COLLATE "C" %[1]s NULLS LAST,
			u.isu COLLATE "C" %[1]s
		`, direction)
	}

	query := fmt.Sprintf(`
		WITH matching AS (
			SELECT u.isu, u.first_name, u.last_name, u.patronymic, sg.group_code
			FROM cores.users u
			LEFT JOIN universities_data.students_groups sg ON sg.user_id = u.isu
			LEFT JOIN universities_data.groups g ON g.code = sg.group_code
			WHERE
				($1 = '' OR EXISTS (SELECT 1 FROM cores.users_roles rf WHERE rf.isu = u.isu AND rf.role = $1))
				AND ($2 = '' OR sg.group_code = $2)
				AND ($3::bigint IS NULL OR g.department_id = $3)
		), page AS (
			SELECT u.* FROM matching u ORDER BY %[1]s LIMIT $4 OFFSET $5
		)
		SELECT u.isu, COALESCE(u.first_name, ''), COALESCE(u.last_name, ''), u.patronymic, u.group_code,
		       ARRAY(SELECT r.role FROM cores.users_roles r WHERE r.isu = u.isu ORDER BY r.role),
		       counts.total
		FROM (SELECT count(*) AS total FROM matching) counts
		LEFT JOIN page u ON TRUE
		ORDER BY %[1]s
	`, orderBy)

	rows, err := u.db.Query(ctx, query, filter.Role, filter.GroupCode, filter.DepartmentID, filter.Limit, filter.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var users []domain.User
	total := 0
	for rows.Next() {
		var usr domain.User
		var isu *string
		if err := rows.Scan(&isu, &usr.FirstName, &usr.LastName, &usr.Patronymic, &usr.GroupCode, &usr.Roles, &total); err != nil {
			return nil, 0, err
		}
		// The count row still exists when there is no user on the requested page.
		if isu != nil {
			usr.ISU = *isu
			users = append(users, usr)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return users, total, nil
}

func (u *userRepository) SetPassword(ctx context.Context, isu, password string) error {
	tx, err := u.db.Begin(ctx)
	if err != nil {
		return err
	}

	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
		} else if err != nil {
			_ = tx.Rollback(ctx)
		} else {
			err = tx.Commit(ctx)
		}
	}()

	const insertQuery = `
		INSERT INTO cores.users_passwords (isu, password) VALUES ($1, $2) ON CONFLICT (isu) DO UPDATE SET password = $2;
	`

	_, err = tx.Exec(ctx, insertQuery, isu, password)
	if err != nil {
		return err
	}

	return nil
}

func (u *userRepository) UpdatePassword(ctx context.Context, isu, oldHash, newHash string) error {
	tag, err := u.db.Exec(ctx, `
		UPDATE cores.users_passwords
		SET password = $3
		WHERE isu = $1 AND password = $2
	`, isu, oldHash, newHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return domain.ErrPasswordChanged
	}
	return nil
}

func (u *userRepository) AddRole(ctx context.Context, isu, role string) error {
	return u.AddRoles(ctx, isu, []string{strings.ToLower(strings.TrimSpace(role))})
}

// AddRoles inserts the whole batch atomically. A stable insert order keeps
// concurrent requests from acquiring the role keys in opposite order.
func (u *userRepository) AddRoles(ctx context.Context, isu string, roles []string) error {
	_, err := u.db.Exec(ctx, `
		INSERT INTO cores.users_roles (isu, role)
		SELECT $1, requested.role
		FROM unnest($2::text[]) AS requested(role)
		ORDER BY requested.role
	`, strings.TrimSpace(isu), roles)

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return domain.ErrRoleAlreadyAssigned
		case "23503":
			return domain.ErrUserNotFound
		}
	}

	return err
}

func (u *userRepository) HasFaceImages(ctx context.Context, isu string) (bool, error) {
	var exists bool
	err := u.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cores.face_images WHERE student_id = $1)`, isu).Scan(&exists)
	return exists, err
}

func (u *userRepository) DeleteFaceImages(ctx context.Context, isu string) error {
	_, err := u.db.Exec(ctx, `DELETE FROM cores.face_images WHERE student_id = $1`, isu)
	return err
}

func (u *userRepository) GetFaceImage(ctx context.Context, isu string, slot domain.FaceSlot) ([]byte, time.Time, error) {
	col := slot.Column()
	if col == "" {
		return nil, time.Time{}, fmt.Errorf("invalid face slot: %q", slot)
	}

	var (
		data      []byte
		updatedAt time.Time
	)
	// slot.Column() возвращает только whitelisted значения (см. domain.FaceSlot),
	// поэтому интерполяция в имя колонки безопасна.
	query := fmt.Sprintf(`SELECT %s, updated_at FROM cores.face_images WHERE student_id = $1`, col)
	err := u.db.QueryRow(ctx, query, isu).Scan(&data, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, domain.ErrFaceImageNotFound
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, updatedAt, nil
}

func (u *userRepository) GetFacesUpdatedAt(ctx context.Context, isu string) (time.Time, error) {
	var updatedAt time.Time
	err := u.db.QueryRow(ctx,
		`SELECT updated_at FROM cores.face_images WHERE student_id = $1`, isu,
	).Scan(&updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, domain.ErrFaceImageNotFound
	}
	return updatedAt, err
}

func (u *userRepository) GetRoles(ctx context.Context, isu string) ([]string, error) {
	isu = strings.TrimSpace(isu)
	if isu == "" {
		return nil, fmt.Errorf("isu is empty")
	}

	// проверка, что пользователь существует
	var exists int
	if err := u.db.QueryRow(ctx, `SELECT 1 FROM cores.users WHERE isu = $1;`, isu).Scan(&exists); err != nil {
		return nil, err
	}

	rows, err := u.db.Query(ctx, `
		SELECT role
		FROM cores.users_roles
		WHERE isu = $1;
	`, isu)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var roles []string
	for rows.Next() {
		var role string
		if err := rows.Scan(&role); err != nil {
			return nil, err
		}
		roles = append(roles, strings.ToLower(role))
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return roles, nil
}
