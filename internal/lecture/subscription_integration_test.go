package lecture

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"monitoring_backend/internal/repository/postgres"
	"monitoring_backend/internal/service"
	"monitoring_backend/internal/ws"
)

func TestResultQueueSubscription(t *testing.T) {
	broker := os.Getenv("ITMO_TEST_DRAIN_AMQP_URL")
	if broker == "" {
		t.Skip("set ITMO_TEST_DRAIN_AMQP_URL to a disposable RabbitMQ broker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := createIsolatedLectureDB(t, ctx)
	if _, err := db.Exec(ctx, `
		INSERT INTO cores.users(isu,first_name,last_name) VALUES ('owner','T','T'),('001001','S','S');
		INSERT INTO universities_data.subjects(id,name) VALUES (10,'Test');
		INSERT INTO universities_data.lectures(id,date,subject_id,teacher_id)
		SELECT id, now(), 10, 'owner' FROM generate_series(8101,8103) id`); err != nil {
		t.Fatal(err)
	}
	conn, err := amqp.Dial(broker)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	visits := postgres.NewLectureVisitsRepository(db)
	hub := ws.NewHub(service.NewVisitService(visits))
	for i, order := range []string{"backend_first", "publisher_first", "incompatible_queue"} {
		t.Run(order, func(t *testing.T) {
			id := int64(8101 + i)
			run := fmt.Sprintf("00000000-0000-4000-8000-%012d", id)
			queue := fmt.Sprintf("itmo.subscription.%d.%d", time.Now().UnixNano(), id)
			defer ch.QueueDelete(queue, false, false, false)
			m := NewManager(hub, broker, postgres.NewLectureRepository(db))
			defer m.closeConsumers()
			call := func(handler http.HandlerFunc, want int) {
				t.Helper()
				payload := fmt.Sprintf(`{"lecture_id":%d,"queue":%q,"run_id":%q,"drain_version":1}`, id, queue, run)
				w := httptest.NewRecorder()
				handler(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(payload)))
				if w.Code != want {
					t.Fatalf("want %d got %d: %s", want, w.Code, w.Body)
				}
			}
			declare := func(args amqp.Table) {
				t.Helper()
				if _, err := ch.QueueDeclare(queue, true, false, false, false, args); err != nil {
					t.Fatal(err)
				}
			}
			publish := func(key string) {
				t.Helper()
				body := fmt.Sprintf(`{"lecture_id":%d,"run_id":%q,"request_id":%q,"person_id":"001001","observed_at":"2026-12-16T14:15:00Z"}`, id, run, key)
				if err := ch.PublishWithContext(ctx, "", queue, true, false, amqp.Publishing{
					DeliveryMode: amqp.Persistent, Body: []byte(body), MessageId: key,
				}); err != nil {
					t.Fatal(err)
				}
			}
			waitRows := func(want int) {
				t.Helper()
				if err := awaitDrainCondition(ctx, func() (bool, error) {
					saved, err := visits.GetRunObservations(ctx, "owner", id, run)
					return saved != nil && len(saved.Items) == want, err
				}); err != nil {
					t.Fatalf("waiting for %d committed observations: %v", want, err)
				}
			}
			if order == "incompatible_queue" {
				declare(amqp.Table{"x-message-ttl": int32(60000)})
				call(m.StartLecture, 503)
				if q, err := ch.QueueInspect(queue); err != nil || q.Consumers != 0 {
					t.Fatalf("broker declaration error ignored: %+v %v", q, err)
				}
				call(m.AbortDrain, 200)
				return
			}
			if order == "publisher_first" {
				declare(nil)
				publish("first")
			}
			call(m.StartLecture, 200)
			if order == "backend_first" {
				// No polling or publisher declaration before the first result.
				publish("first")
				declare(nil)
			}
			call(m.StartLecture, 200)
			if q, err := ch.QueueInspect(queue); err != nil || q.Consumers != 1 {
				t.Fatalf("expected a single confirmed subscription: %+v %v", q, err)
			}
			waitRows(1)
			if order == "backend_first" {
				current := m.running[id]
				// A server-side cancellation removes the queue. Only a live
				// producer may recreate it, never a delayed reconnect.
				_, disconnected := current.status()
				if _, err := ch.QueueDelete(queue, false, false, false); err != nil {
					t.Fatal(err)
				}
				wait := func(change <-chan struct{}) {
					t.Helper()
					select {
					case <-change:
					case <-ctx.Done():
						t.Fatal("subscription state did not change")
					}
				}
				wait(disconnected)
				ready, retried := current.status()
				if ready {
					t.Fatal("readiness remained true after server cancellation")
				}
				wait(retried)
				if ready, _ := current.status(); ready {
					t.Fatal("reconnect recreated the deleted queue")
				}
				declare(nil)
				publish("first")  // redelivery
				publish("second") // distinct request at the same instant
				waitRows(2)
				if ready, _ := current.status(); !ready {
					t.Fatal("subscription not restored")
				}

				// A restarted v1 recognizer must register before it can start
				// its publisher. No publisher can declare this lost queue yet.
				_, disconnected = current.status()
				if _, err := ch.QueueDelete(queue, false, false, false); err != nil {
					t.Fatal(err)
				}
				wait(disconnected)
				call(m.StartLecture, 200)
				publish("third")
				waitRows(3)
				if q, err := ch.QueueInspect(queue); err != nil || q.Consumers != 1 {
					t.Fatalf("re-registration needs exactly one consumer: %+v %v", q, err)
				}
			}
			call(m.CompleteDrain, 200)
			if _, err := ch.QueueDelete(queue, true, false, false); err != nil {
				t.Fatalf("stop left the consumer attached: %v", err)
			}
			call(m.StartLecture, 200) // completed registration must not restart the worker
			probe, err := conn.Channel()
			if err != nil {
				t.Fatal(err)
			}
			var missing *amqp.Error
			if _, err := probe.QueueInspect(queue); !errors.As(err, &missing) || missing.Code != amqp.NotFound {
				t.Fatalf("completed run recreated the queue: %v", err)
			}
		})
	}
}
