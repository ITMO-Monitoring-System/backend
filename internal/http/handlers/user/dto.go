package user

import "encoding/json"

type AddUserRequest struct {
	ISU          string   `json:"isu" validate:"required"`
	Name         string   `json:"name" validate:"required"`
	LastName     string   `json:"last_name" validate:"required"`
	Patronymic   *string  `json:"patronymic"`
	Password     string   `json:"password" validate:"required"`
	Roles        []string `json:"roles,omitempty"`
	DepartmentID *int64   `json:"department_id,omitempty"`
	GroupCode    *string  `json:"group_code,omitempty"`
}

type AddUserFacesRequest struct {
	ISU             string `json:"isu"`
	LeftFacePhoto   []byte `json:"left_face_photo"`
	RightFacePhoto  []byte `json:"right_face_photo"`
	CenterFacePhoto []byte `json:"center_face_photo"`
}

type AddUserRoleRequest struct {
	ISU   string   `json:"isu"`
	Role  string   `json:"role,omitempty"`
	Roles []string `json:"roles,omitempty"`
}

type AddUserRolesResponse struct {
	ISU   string   `json:"isu"`
	Roles []string `json:"roles"`
}

type GetUserRolesResponse struct {
	ISU   string   `json:"isu"`
	Roles []string `json:"roles"`
}

type UserResponse struct {
	ISU        string   `json:"isu"`
	FirstName  string   `json:"first_name"`
	LastName   string   `json:"last_name"`
	Patronymic *string  `json:"patronymic,omitempty"`
	GroupCode  *string  `json:"group_code,omitempty"`
	Roles      []string `json:"roles"`
}

type UserProfileResponse struct {
	UserResponse
	DepartmentName *string `json:"department_name,omitempty"`
}

type ListUsersRequest struct {
	Limit        int
	Offset       int
	Role         string
	DepartmentID *int64
	GroupCode    string
	// SortBy is one of "isu", "first_name", "last_name" (default "last_name").
	SortBy   string
	SortDesc bool
}

type ListUsersResponse struct {
	Users           []UserResponse `json:"users"`
	Total           int            `json:"total"`
	BulkDeleteLimit int            `json:"bulk_delete_limit"`
}

type BulkDeleteUsersRequest struct {
	Isus []string `json:"isus"`
}

type BulkUserSkipped struct {
	ISU    string `json:"isu"`
	Reason string `json:"reason"`
}

type BulkDeleteUsersResult struct {
	Deleted []string          `json:"deleted"`
	Skipped []BulkUserSkipped `json:"skipped"`
}

type FacesMetaResponse struct {
	MaxPhotoMiB int      `json:"max_photo_mib"`
	HasFaces    bool     `json:"has_faces"`
	UpdatedAt   *string  `json:"updated_at,omitempty"`
	Slots       []string `json:"slots,omitempty"`
}

type UpdateProfileRequest struct {
	FirstName  string          `json:"first_name"`
	LastName   string          `json:"last_name"`
	Patronymic json.RawMessage `json:"patronymic,omitempty" swaggertype:"string" extensions:"x-nullable"`
}

type ProfileResponse struct {
	ISU        string  `json:"isu"`
	FirstName  string  `json:"first_name"`
	LastName   string  `json:"last_name"`
	Patronymic *string `json:"patronymic,omitempty"`
}
