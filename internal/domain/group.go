package domain

import "errors"

var ErrGroupNotFound = errors.New("group not found")
var ErrGroupsNotFound = errors.New("groups not found")
var ErrGroupCodeTaken = errors.New("group code already exists")

type Group struct {
	Code         string
	DepartmentID int64
	StudentCount int64
}
