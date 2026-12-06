package domain

import "errors"

var ErrGroupNotFound = errors.New("group not found")
var ErrGroupsNotFound = errors.New("groups not found")
var ErrGroupCodeTaken = errors.New("group code already exists")
var ErrGroupChanged = errors.New("Группа уже изменилась. Обновите список и откройте её снова.")

type Group struct {
	Code         string
	DepartmentID int64
	StudentCount int64
	Revision     int64
}
