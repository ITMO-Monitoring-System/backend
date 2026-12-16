package app

import (
	"context"
	"errors"
	"fmt"
	jwt "monitoring_backend/internal/auth"
	"monitoring_backend/internal/config"
	"monitoring_backend/internal/http/handlers/auth"
	"monitoring_backend/internal/http/handlers/consent"
	"monitoring_backend/internal/http/handlers/service/dataset"
	"monitoring_backend/internal/http/handlers/visits"
	"monitoring_backend/internal/http/middleware"
	"monitoring_backend/internal/service/services"

	"monitoring_backend/internal/http/handlers/department"
	"monitoring_backend/internal/http/handlers/group"
	lecture2 "monitoring_backend/internal/http/handlers/lecture"
	"monitoring_backend/internal/http/handlers/practice"
	"monitoring_backend/internal/http/handlers/student_group"
	"monitoring_backend/internal/http/handlers/subject"
	"monitoring_backend/internal/http/handlers/user"
	"monitoring_backend/internal/lecture"
	"monitoring_backend/internal/repository/postgres"

	"monitoring_backend/internal/service"
	"monitoring_backend/internal/ws"
	"net/http"
	"os"
	"strings"
	"time"

	httpHandler "monitoring_backend/internal/http/handlers"
	httpRouter "monitoring_backend/internal/http/router"

	"github.com/jackc/pgx/v5/pgxpool"
)

type App struct {
	cfg            *config.Config
	db             *pgxpool.Pool
	server         *http.Server
	lectureManager *lecture.Manager
}

func New(cfg *config.Config, db *pgxpool.Pool, jwtManager *jwt.JWTManager) *App {
	health := httpHandler.New(db)

	// repositories
	userRepo := postgres.NewUserRepository(db)
	deptRepo := postgres.NewDepartmentRepository(db)
	groupRepo := postgres.NewGroupRepository(db)
	sgRepo := postgres.NewStudentGroupRepository(db)
	subjRepo := postgres.NewSubjectRepository(db)
	lecRepo := postgres.NewLectureRepositoryWithTimeZones(db, cfg.LectureTimeZones)
	pracRepo := postgres.NewPracticeRepository(db)
	pracGroupRepo := postgres.NewPracticeGroupRepository(db)
	datasetRepo := postgres.NewDatasetRepository(db)
	lectureVisitsRepo := postgres.NewLectureVisitsRepositoryWithTimeZones(db, cfg.LectureTimeZones)
	consentRepo := postgres.NewConsentRepository(db)

	// services
	visitsServ := service.NewVisitService(lectureVisitsRepo)
	userServ := service.NewUserService(userRepo, consentRepo)
	consentServ := service.NewConsentService(consentRepo, userRepo)
	deptServ := service.NewDepartmentService(deptRepo)
	groupServ := service.NewGroupService(groupRepo)
	sgServ := service.NewStudentGroupService(sgRepo)
	subjServ := service.NewSubjectService(db, subjRepo)
	lecServ := service.NewLectureService(lecRepo)
	pracServ := service.NewPracticeService(db, pracRepo, pracGroupRepo)
	datasetServ := services.NewDatasetService(datasetRepo)
	authServ := service.NewAuthService(userRepo, jwtManager, sgRepo, consentRepo)

	// handlers
	userHandler := user.NewUserHandler(userServ, cfg.FaceUpload)
	consentHandler := consent.NewConsentHandler(consentServ)
	deptHandler := department.NewDepartmentHandler(deptServ)
	groupHandler := group.NewGroupHandler(groupServ)
	sgHandler := student_group.NewStudentGroupHandler(sgServ)
	subjHandler := subject.NewSubjectHandler(subjServ)
	lecHandler := lecture2.NewLectureHandler(lecServ)
	pracHandler := practice.NewPracticeHandler(pracServ)
	datasetHandler := dataset.NewDatasetHandler(datasetServ)
	authHandler := auth.NewAuthHandler(authServ)
	visitsHandler := visits.NewVisitsHandler(visitsServ)

	wsHub := ws.NewHub(visitsServ)
	lectureManager := lecture.NewManager(wsHub, cfg.Rabbit.AMPQURL, lecRepo)

	r := httpRouter.New(httpRouter.Dependencies{
		AuthHandler:    authHandler,
		Health:         health,
		Department:     deptHandler,
		Group:          groupHandler,
		StudentGroup:   sgHandler,
		Subject:        subjHandler,
		Lecture:        lecHandler,
		Practice:       pracHandler,
		User:           userHandler,
		Consent:        consentHandler,
		WsHub:          wsHub,
		LectureManager: lectureManager,
		DataSet:        datasetHandler,
		VisitsHandler:  visitsHandler,

		JWTManager: jwtManager,
	})

	r.Use(middleware.NewLoggingMiddleware)
	var handler http.Handler = r

	// создаём конфиг CORS
	corsMiddleware := middleware.NewCORS(middleware.CORSConfig{
		AllowedOrigins: []string{"*"}, // в продакшене укажи домены
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Content-Type", "Authorization"},
	})

	handler = corsMiddleware(handler)

	return &App{
		cfg:            cfg,
		db:             db,
		lectureManager: lectureManager,
		server: &http.Server{
			Addr:         fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port),
			Handler:      handler,
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 10 * time.Second,
			IdleTimeout:  10 * time.Second,
		},
	}
}

func (a *App) Run(ctx context.Context) error {
	recoveryCtx, stopRecovery := context.WithCancel(ctx)
	defer stopRecovery()
	statusURL := strings.TrimSpace(os.Getenv("RECOGNIZING_STATUS_URL"))
	if statusURL == "" {
		statusURL = "http://face_recognizing:8180/api/lecture/status"
	}
	go a.lectureManager.Maintain(recoveryCtx, statusURL)

	errCh := make(chan error, 1)

	go func() {
		errCh <- a.server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return a.server.Shutdown(shCtx)

	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
