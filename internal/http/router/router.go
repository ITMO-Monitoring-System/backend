package router

import (
	auth2 "monitoring_backend/internal/auth"
	"monitoring_backend/internal/http/handlers"
	"monitoring_backend/internal/http/handlers/auth"
	"monitoring_backend/internal/http/handlers/consent"
	"monitoring_backend/internal/http/handlers/department"
	"monitoring_backend/internal/http/handlers/group"
	lecture2 "monitoring_backend/internal/http/handlers/lecture"
	"monitoring_backend/internal/http/handlers/practice"
	"monitoring_backend/internal/http/handlers/service/dataset"
	"monitoring_backend/internal/http/handlers/student_group"
	"monitoring_backend/internal/http/handlers/subject"
	"monitoring_backend/internal/http/handlers/user"
	"monitoring_backend/internal/http/handlers/visits"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/http/response"
	"monitoring_backend/internal/lecture"
	"monitoring_backend/internal/ws"
	"net/http"

	"github.com/gorilla/mux"
	httpSwagger "github.com/swaggo/http-swagger"
)

type Dependencies struct {
	Health *handlers.Handler

	AuthHandler *auth.AuthHandler

	Department    *department.DepartmentHandler
	Group         *group.GroupHandler
	StudentGroup  *student_group.StudentGroupHandler
	Subject       *subject.SubjectHandler
	Lecture       *lecture2.LectureHandler
	Practice      *practice.PracticeHandler
	User          *user.UserHandler
	Consent       *consent.ConsentHandler
	VisitsHandler *visits.VisitsHandler

	DataSet *dataset.DatasetHandler

	WsHub          *ws.Hub
	LectureManager *lecture.Manager
	JWTManager     *auth2.JWTManager
}

func New(d Dependencies) *mux.Router {
	r := mux.NewRouter()

	jwtMW := middleware.JWT(d.JWTManager)
	adminRole := middleware.RequireRole("admin")
	adminOnly := func(handler http.HandlerFunc) http.Handler {
		return jwtMW(adminRole(handler))
	}

	r.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response.WriteError(w, http.StatusNotFound, "not_found")
	})

	api := r.PathPrefix("/api").Subrouter()

	api.HandleFunc("/health", d.Health.Health).Methods(http.MethodGet)
	api.HandleFunc("/ws", ws.Handler(d.WsHub))

	// auth
	authGroup := api.PathPrefix("/auth").Subrouter()
	authGroup.HandleFunc("/login", d.AuthHandler.Login).Methods(http.MethodPost)
	authGroup.HandleFunc("/register", d.AuthHandler.Register).Methods(http.MethodPost)

	authProtected := api.PathPrefix("/auth").Subrouter()
	authProtected.Use(jwtMW)
	authProtected.HandleFunc("/me", d.AuthHandler.Me).Methods(http.MethodGet)
	authProtected.HandleFunc("/change-password", d.AuthHandler.ChangePassword).Methods(http.MethodPost)

	// lectures (protected)
	lectureGroup := api.PathPrefix("/lecture").Subrouter()
	lectureGroup.Use(jwtMW, middleware.RequireRole("teacher"))
	lectureGroup.HandleFunc("/start", d.LectureManager.StartOwnedLecture).Methods(http.MethodPost)
	lectureGroup.HandleFunc("/stop", d.LectureManager.StopOwnedLecture).Methods(http.MethodPost)

	api.HandleFunc("/departments", d.Department.List).Methods("GET")
	api.Handle("/departments", adminOnly(d.Department.Create)).Methods("POST")
	api.HandleFunc("/departments/{id:[0-9]+}", d.Department.GetByID).Methods("GET")
	api.Handle("/departments/{id:[0-9]+}", adminOnly(d.Department.Delete)).Methods("DELETE")
	api.Handle("/departments/{id:[0-9]+}", jwtMW(http.HandlerFunc(d.Department.Update))).Methods(http.MethodPut)
	api.HandleFunc("/departments/code/{code}", d.Department.GetByCode).Methods("GET")

	api.HandleFunc("/departments/{department_id:[0-9]+}/groups", d.Group.ListByDepartment).Methods("GET")
	api.Handle("/groups", jwtMW(http.HandlerFunc(d.Group.Create))).Methods(http.MethodPost)
	api.Handle("/groups/bulk", jwtMW(http.HandlerFunc(d.Group.BulkCreate))).Methods(http.MethodPost)
	api.HandleFunc("/groups/{code}", d.Group.GetByCode).Methods("GET")
	api.Handle("/groups/{code}", adminOnly(d.Group.Update)).Methods(http.MethodPut)
	api.Handle("/groups/{code}", adminOnly(d.Group.Delete)).Methods("DELETE")

	api.Handle("/students/{isu}/group", adminOnly(d.StudentGroup.SetUserGroup)).Methods("PUT")
	api.HandleFunc("/students/{isu}/group", d.StudentGroup.GetUserGroup).Methods("GET")
	api.Handle("/students/{isu}/group", adminOnly(d.StudentGroup.RemoveUserGroup)).Methods("DELETE")
	api.HandleFunc("/groups/{code}/students", d.StudentGroup.ListUsersByGroup).Methods("GET")

	api.Handle("/subjects", adminOnly(d.Subject.Create)).Methods("POST")
	api.HandleFunc("/subjects", d.Subject.List).Methods("GET")
	api.HandleFunc("/subjects/{id:[0-9]+}", d.Subject.GetByID).Methods("GET")
	api.Handle("/subjects/{id:[0-9]+}", adminOnly(d.Subject.Delete)).Methods("DELETE")
	api.Handle("/subjects/{id:[0-9]+}", jwtMW(http.HandlerFunc(d.Subject.Update))).Methods(http.MethodPut)
	api.HandleFunc("/subjects/by-name/{name}", d.Subject.GetByName).Methods("GET")

	api.Handle("/lectures", jwtMW(http.HandlerFunc(d.Lecture.Create))).Methods(http.MethodPost)
	api.Handle("/lectures/{id:[0-9]+}", jwtMW(http.HandlerFunc(d.Lecture.Update))).Methods(http.MethodPut)
	api.Handle("/lectures/{id:[0-9]+}", jwtMW(http.HandlerFunc(d.Lecture.Delete))).Methods(http.MethodDelete)
	api.HandleFunc("/lectures/{id:[0-9]+}", d.Lecture.GetByID).Methods("GET")
	api.HandleFunc("/teachers/{isu}/lectures", d.Lecture.ListByTeacher).Methods("GET")
	api.HandleFunc("/subjects/{id:[0-9]+}/lectures", d.Lecture.ListBySubject).Methods("GET")
	api.HandleFunc("/groups/{code}/lectures", d.Lecture.ListByGroup).Methods("GET")

	api.HandleFunc("/practices", d.Practice.Create).Methods("POST")
	api.HandleFunc("/practices/{id:[0-9]+}", d.Practice.GetByID).Methods("GET")
	api.HandleFunc("/teachers/{isu}/practices", d.Practice.ListByTeacher).Methods("GET")
	api.HandleFunc("/subjects/{id:[0-9]+}/practices", d.Practice.ListBySubject).Methods("GET")
	api.HandleFunc("/groups/{code}/practices", d.Practice.ListByGroup).Methods("GET")

	// visits
	visitsGroup := api.PathPrefix("/visits").Subrouter()
	visitsGroup.Use(jwtMW)
	visitsGroup.HandleFunc("/lectures/subjects", d.VisitsHandler.GetVisitedSubjects).Methods(http.MethodGet)
	visitsGroup.HandleFunc("/lectures/{subject_id}", d.VisitsHandler.GetStudentLecturesBySubject).Methods(http.MethodGet)
	visitsGroup.HandleFunc("/teacher/{subject_id}/report", d.VisitsHandler.GetTeacherReport).Methods(http.MethodGet)
	visitsGroup.HandleFunc("/teacher/{subject_id}/lectures", d.VisitsHandler.GetTeacherLecturesBySubject).Methods(http.MethodGet)
	visitsGroup.HandleFunc("/teacher/{lecture_id}/groups", d.VisitsHandler.GetLectureGroups).Methods(http.MethodGet)
	visitsGroup.HandleFunc("/teacher/{lecture_id}/{group_code}/students", d.VisitsHandler.GetLectureGroupStudents).Methods(http.MethodGet)
	visitsGroup.HandleFunc("/teacher/subjects", d.VisitsHandler.GetTeacherSubjects).Methods(http.MethodGet)
	// Wrap JWT too, so no-store applies even when authentication fails.
	api.Handle("/visits/teacher/lectures/{lecture_id}/journal",
		middleware.NoStore(jwtMW(http.HandlerFunc(d.VisitsHandler.GetLectureJournal)))).Methods(http.MethodGet)
	visitsGroup.Handle("/teacher/lectures/{lecture_id}/runs/{run_id}/observations",
		middleware.RequireRole("teacher")(http.HandlerFunc(d.VisitsHandler.GetRunObservations))).Methods(http.MethodGet)

	// admin: users list + delete
	usersAdminGroup := api.PathPrefix("/users").Subrouter()
	usersAdminGroup.Use(jwtMW)
	usersAdminGroup.HandleFunc("", d.User.ListUsers).Methods(http.MethodGet)
	usersAdminGroup.HandleFunc("", d.User.BulkDeleteUsers).Methods(http.MethodDelete)
	usersAdminGroup.HandleFunc("/{isu}", d.User.DeleteUser).Methods(http.MethodDelete)

	// cores
	userGroup := api.PathPrefix("/user").Subrouter()
	adminGroup := userGroup.PathPrefix("/admin").Subrouter()
	adminGroup.Use(jwtMW)
	adminGroup.Handle("/profile", adminRole(http.HandlerFunc(d.User.GetUserProfile))).Methods(http.MethodGet)

	adminGroup.HandleFunc("/create", d.User.AddUser).Methods(http.MethodPost)
	adminGroup.HandleFunc("/roles", d.User.AddRole).Methods(http.MethodPost)

	userProtected := userGroup.PathPrefix("").Subrouter()
	userProtected.Use(jwtMW)
	userProtected.HandleFunc("/upload/faces", d.User.UploadMyFaces).Methods(http.MethodPost)
	userProtected.HandleFunc("/upload/faces/{isu}", d.User.UploadFaces).Methods(http.MethodPost)
	userProtected.HandleFunc("/faces/me/meta", d.User.GetMyFacesMeta).Methods(http.MethodGet)
	userProtected.HandleFunc("/faces/me/{slot}", d.User.GetMyFace).Methods(http.MethodGet)
	userProtected.HandleFunc("/me", d.User.UpdateMyProfile).Methods(http.MethodPut)

	// consents (protected)
	consentGroup := userGroup.PathPrefix("/consents").Subrouter()
	consentGroup.Use(jwtMW)
	consentGroup.HandleFunc("", d.Consent.List).Methods(http.MethodGet)
	consentGroup.HandleFunc("/biometric", d.Consent.GiveBiometric).Methods(http.MethodPost)
	consentGroup.HandleFunc("/biometric", d.Consent.RevokeBiometric).Methods(http.MethodDelete)

	userGroup.Handle("/roles", adminOnly(d.User.GetRoles)).Methods(http.MethodGet)

	// services
	serviceGroup := api.PathPrefix("/service").Subrouter()
	serviceGroup.HandleFunc("/ready", d.LectureManager.Readiness).Methods(http.MethodGet)
	serviceGroup.HandleFunc("/dataset", d.DataSet.Get).Methods(http.MethodGet)
	serviceGroup.HandleFunc("/lecture/{id}/exists", d.LectureManager.CheckLecture).Methods(http.MethodGet)
	serviceGroup.HandleFunc("/lecture/start", d.LectureManager.StartLecture).Methods(http.MethodPost)
	serviceGroup.HandleFunc("/lecture/stop", d.LectureManager.StopLecture).Methods(http.MethodPost)

	serviceGroup.HandleFunc("/lecture/{lecture_id}/run-state", d.LectureManager.CurrentDrain).Methods(http.MethodGet)
	serviceGroup.HandleFunc("/lecture/{lecture_id}/runs/{run_id}/drain/request", d.LectureManager.RequestDrain).Methods(http.MethodPost)
	serviceGroup.HandleFunc("/lecture/drain/complete", d.LectureManager.CompleteDrain).Methods(http.MethodPost)
	serviceGroup.HandleFunc("/lecture/drain/abort", d.LectureManager.AbortDrain).Methods(http.MethodPost)
	serviceGroup.HandleFunc("/lecture/drain/cleanup", d.LectureManager.AcknowledgeDrainCleanup).Methods(http.MethodPost)
	serviceGroup.HandleFunc("/lecture/{lecture_id}/drain/active", d.LectureManager.ActiveDrain).Methods(http.MethodGet)
	serviceGroup.HandleFunc("/lecture/{lecture_id}/runs/{run_id}/drain", d.LectureManager.DrainStatus).Methods(http.MethodGet)

	serviceGroup.HandleFunc("/lecture/{lecture_id}/runs/{run_id}/outcomes/{request_id}", d.LectureManager.ObservationOutcome).Methods(http.MethodGet)
	serviceGroup.HandleFunc("/lecture/{lecture_id}/runs/{run_id}/observations/{request_id}", d.LectureManager.ObservationCommitted).Methods(http.MethodGet)

	r.PathPrefix("/swagger/").Handler(httpSwagger.WrapHandler)

	return r
}
