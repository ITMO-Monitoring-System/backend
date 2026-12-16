package lecture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	amqp "github.com/rabbitmq/amqp091-go"

	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
	"monitoring_backend/internal/ws"
)

// The result consumer, database operations and service handlers are real. The
// recognizer's side of the handshake is driven by the test over those handlers.
func TestDrainWaitsForCommittedObservation(t *testing.T) {
	amqpURL := os.Getenv("ITMO_TEST_DRAIN_AMQP_URL")
	if amqpURL == "" {
		t.Skip("set ITMO_TEST_DRAIN_AMQP_URL to a disposable RabbitMQ broker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db := createIsolatedLectureDB(t, ctx)
	if _, err := db.Exec(ctx, `INSERT INTO cores.users(isu,first_name,last_name)
		VALUES ('drain-teacher','Test','Teacher'),('drain-student','Test','Student');
		INSERT INTO universities_data.subjects(id,name) VALUES (8501,'Drain test');
		INSERT INTO universities_data.lectures(id,date,subject_id,teacher_id)
		SELECT id, now(), 8501, 'drain-teacher' FROM generate_series(8501,8503) AS id`); err != nil {
		t.Fatal(err)
	}
	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if err := ch.Confirm(false); err != nil {
		t.Fatal(err)
	}
	acks := make(drainAckLog, 16)
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(acks, nil)))
	defer slog.SetDefault(previousLogger)

	repo := postgres.NewLectureRepository(db)
	visits := postgres.NewLectureVisitsRepository(db)
	hub := ws.NewHub(service.NewVisitService(visits))
	for i, timing := range []string{"commit_before_stop", "stop_before_commit", "timeout_and_retry"} {
		t.Run(timing, func(t *testing.T) {
			caseCtx, cancelCase := context.WithTimeout(ctx, 10*time.Second)
			defer cancelCase()
			lectureID := int64(8501 + i)
			run := fmt.Sprintf("00000000-0000-4000-8000-%012d", lectureID)
			observedAt := time.Now().UTC().Truncate(time.Microsecond)
			queue := fmt.Sprintf("itmo.stop.regression.%d.%d", time.Now().UnixNano(), lectureID)
			if _, err := ch.QueueDeclare(queue, false, false, false, false, nil); err != nil {
				t.Fatal(err)
			}
			defer ch.QueueDelete(queue, false, false, false)
			manager := NewManager(hub, amqpURL, repo)
			defer func() { manager.closeConsumers() }()
			call := func(c context.Context, method string, handler http.HandlerFunc, body string) *httptest.ResponseRecorder {
				request := httptest.NewRequestWithContext(c, method, "/", strings.NewReader(body))
				request = mux.SetURLVars(request, map[string]string{
					"lecture_id": fmt.Sprint(lectureID), "run_id": run, "request_id": "last-match",
				})
				response := httptest.NewRecorder()
				handler(response, request)
				return response
			}
			payload := fmt.Sprintf(`{"lecture_id":%d,"run_id":%q,"queue":%q,"drain_version":1}`, lectureID, run, queue)
			if w := call(caseCtx, http.MethodPost, manager.StartLecture, payload); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"drain_version":1`) {
				t.Fatalf("start returned %d %s", w.Code, w.Body)
			}
			gate, err := db.Begin(caseCtx)
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Rollback(context.Background())
			if _, err := gate.Exec(caseCtx, "LOCK TABLE visits.lectures_visiting IN SHARE MODE"); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]any{
				"lecture_id": lectureID, "run_id": run, "request_id": "last-match", "person_id": "drain-student", "observed_at": observedAt,
			})
			if err != nil {
				t.Fatal(err)
			}
			publish := func() {
				t.Helper()
				confirmation, err := ch.PublishWithDeferredConfirmWithContext(caseCtx, "", queue, true, false, amqp.Publishing{Body: body, MessageId: "last-match"})
				if err != nil {
					t.Fatal(err)
				}
				if accepted, err := confirmation.WaitContext(caseCtx); err != nil || !accepted {
					t.Fatalf("match publisher confirm: %t %v", accepted, err)
				}
			}
			publish()
			if err := awaitDrainCondition(caseCtx, func() (bool, error) {
				var blocked bool
				err := db.QueryRow(caseCtx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE
					relation='visits.lectures_visiting'::regclass AND mode='RowExclusiveLock' AND NOT granted)`).Scan(&blocked)
				return blocked, err
			}); err != nil {
				t.Fatalf("writer did not reach PostgreSQL lock: %v", err)
			}
			checkSaved := func(wantState string, total int) int64 {
				t.Helper()
				saved, err := visits.GetRunObservations(caseCtx, "drain-teacher", lectureID, run)
				if err != nil || saved == nil || saved.State != wantState || len(saved.Items) != total {
					t.Fatalf("expected %s/%d, got %+v %v", wantState, total, saved, err)
				}
				if total == 1 && (saved.Items[0].User.ISU != "drain-student" || !saved.Items[0].ObservedAt.Equal(observedAt) || saved.Items[0].AttendanceID <= 0) {
					t.Fatalf("incorrect saved observation: %+v", saved.Items[0])
				}
				if total == 1 {
					return saved.Items[0].AttendanceID
				}
				return 0
			}
			checkSaved("running", 0)
			waitAck := func() {
				t.Helper()
				select {
				case event := <-acks:
					if event.RunID != run || event.RequestID != "last-match" {
						t.Fatalf("unexpected result ACK: %+v", event)
					}
				case <-caseCtx.Done():
					t.Fatal("result consumer did not ACK the match")
				}
			}
			release := func() {
				t.Helper()
				if err := gate.Rollback(caseCtx); err != nil {
					t.Fatal(err)
				}
			}
			type pendingStop struct {
				waiting <-chan struct{}
				done    <-chan error
			}
			beginStop := func(c context.Context) pendingStop {
				waiting, done := make(chan struct{}, 1), make(chan error, 1)
				go func() {
					if err := awaitDrainCondition(c, func() (bool, error) {
						w := call(c, http.MethodGet, manager.ObservationCommitted, "")
						if err := c.Err(); err != nil {
							return false, err
						}
						switch w.Code {
						case http.StatusOK:
							return true, nil
						case http.StatusNotFound:
							select {
							case waiting <- struct{}{}:
							default:
							}
							return false, nil
						}
						return false, fmt.Errorf("lookup returned %d %s", w.Code, w.Body)
					}); err != nil {
						done <- err
						return
					}
					w := call(c, http.MethodPost, manager.CompleteDrain, payload)
					if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"completed":true`) {
						done <- fmt.Errorf("complete returned %d %s", w.Code, w.Body)
						return
					}
					done <- nil
				}()
				return pendingStop{waiting, done}
			}
			var stop pendingStop
			if timing == "commit_before_stop" {
				release()
				waitAck()
				checkSaved("running", 1)
				stop = beginStop(caseCtx)
			} else {
				attempt := caseCtx
				if timing == "timeout_and_retry" {
					var cancelAttempt context.CancelFunc
					attempt, cancelAttempt = context.WithTimeout(caseCtx, 300*time.Millisecond)
					defer cancelAttempt()
				}
				stop = beginStop(attempt)
				select {
				case <-stop.waiting:
				case err := <-stop.done:
					t.Fatalf("stop returned before blocked lookup: %v", err)
				case <-caseCtx.Done():
					t.Fatal("stop did not enter the drain")
				}
				if w := call(caseCtx, http.MethodPost, manager.StopLecture, payload); w.Code != http.StatusConflict {
					t.Fatalf("legacy stop bypassed the drain: %d %s", w.Code, w.Body)
				}
				withoutRun := fmt.Sprintf(`{"lecture_id":%d}`, lectureID)
				if w := call(caseCtx, http.MethodPost, manager.StopLecture, withoutRun); w.Code != http.StatusConflict {
					t.Fatalf("runless legacy stop did not report pending: %d %s", w.Code, w.Body)
				}
				checkSaved("running", 0)
				select {
				case event := <-acks:
					t.Fatalf("result acknowledged before commit: %+v", event)
				default:
				}
				if timing == "timeout_and_retry" {
					if err := <-stop.done; !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("expected stop timeout, got %v", err)
					}
					checkSaved("running", 0)
					// Simulate an output consumer connection loss and backend restart.
					// Recovery must restore the protected consumer during a status outage.
					manager.closeConsumers()
					manager = NewManager(hub, amqpURL, repo)
					down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusServiceUnavailable)
					}))
					defer down.Close()
					if err := manager.reconcile(caseCtx, down.Client(), down.URL, time.Now()); err == nil {
						t.Fatal("expected status outage")
					}
					publish() // A duplicate from an ambiguous output confirm uses the same ID.
					release()
					waitAck()
					waitAck()
					stop = beginStop(caseCtx)
				} else {
					release()
					waitAck()
				}
			}
			select {
			case err := <-stop.done:
				if err != nil {
					t.Fatal(err)
				}
			case <-caseCtx.Done():
				t.Fatal("completion timed out")
			}
			attendanceID := checkSaved("completed", 1)
			var attendance int
			if err := db.QueryRow(caseCtx, `SELECT count(*) FROM visits.lectures_visiting WHERE lecture_id=$1`, lectureID).Scan(&attendance); err != nil || attendance != 1 {
				t.Fatalf("expected one visit, got %d: %v", attendance, err)
			}
			// Simulate a lost completion reply and fresh manager with no in-memory state.
			restarted := NewManager(hub, amqpURL, repo)
			if w := call(caseCtx, http.MethodGet, restarted.DrainStatus, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"completed":true`) {
				t.Fatalf("durable status returned %d %s", w.Code, w.Body)
			}
			if w := call(caseCtx, http.MethodGet, restarted.ActiveDrain, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), run) {
				t.Fatalf("archive cleanup did not fence new start: %d %s", w.Code, w.Body)
			}
			if w := call(caseCtx, http.MethodPost, restarted.CompleteDrain, payload); w.Code != http.StatusOK {
				t.Fatalf("completion retry returned %d %s", w.Code, w.Body)
			}
			t.Logf("run_id=%s request_id=last-match attendance_id=%d visits=%d state=completed observed_at=%s", run, attendanceID, attendance, observedAt.Format(time.RFC3339Nano))
		})
	}
}

func awaitDrainCondition(ctx context.Context, check func() (bool, error)) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if ok, err := check(); ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

type drainAck struct {
	Event     string `json:"event"`
	RunID     string `json:"run_id"`
	RequestID string `json:"request_id"`
}

type drainAckLog chan drainAck

func (l drainAckLog) Write(p []byte) (int, error) {
	var event drainAck
	if json.Unmarshal(p, &event) == nil && event.Event == "recognition_acked" {
		l <- event
	}
	return len(p), nil
}
