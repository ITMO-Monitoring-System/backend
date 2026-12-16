package rabbit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	amqp "github.com/rabbitmq/amqp091-go"

	"monitoring_backend/internal/domain"
	"monitoring_backend/internal/ws"
)

// StartConsumer читает очередь queue из RabbitMQ и рассылает сообщения всем WS-клиентам lecture_id.
// Реализован reconnect loop: если RabbitMQ временно недоступен — переподключаемся.
func StartConsumer(ctx context.Context, amqpURL string, queue string, lectureID int64, hub *ws.Hub) {
	StartConsumerWithStatus(ctx, amqpURL, queue, lectureID, hub, nil)
}

// StartConsumerWithStatus reports whether the results queue has a live subscription.
func StartConsumerWithStatus(ctx context.Context, amqpURL string, queue string, lectureID int64, hub *ws.Hub, onReady func(bool)) {
	backoff := 1 * time.Second
	maxBackoff := 20 * time.Second

	for {
		select {
		case <-ctx.Done():
			log.Printf("rabbit consumer context canceled (lecture_id=%d queue=%s)", lectureID, queue)
			return
		default:
		}

		log.Printf("rabbit consumer connecting (lecture_id=%d queue=%s)", lectureID, queue)
		err := consumeOnce(ctx, amqpURL, queue, lectureID, hub, onReady)
		if onReady != nil {
			onReady(false)
		}
		if err == nil {
			log.Printf("rabbit consumer stopped (lecture_id=%d queue=%s)", lectureID, queue)
			return
		}
		slog.Warn("consumer_reconnect", "service", "backend", "event", "consumer_reconnect", "lecture_id", lectureID, "error_type", fmt.Sprintf("%T", err))

		select {
		case <-ctx.Done():
			log.Printf("rabbit consumer canceled during backoff (lecture_id=%d queue=%s)", lectureID, queue)
			return
		case <-time.After(backoff):
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func consumeOnce(ctx context.Context, amqpURL string, queue string, lectureID int64, hub *ws.Hub, onReady func(bool)) error {
	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()

	// QoS: чтобы не заливать память при ручных ack
	if err := ch.Qos(50, 0, false); err != nil {
		return err
	}

	msgs, err := ch.Consume(
		queue,
		"",    // consumer tag
		false, // autoAck = false (делаем ack сами)
		false, // exclusive
		false, // noLocal (не используется)
		false, // noWait
		nil,
	)
	if err != nil {
		return err
	}
	if onReady != nil {
		onReady(true)
	}
	log.Printf("rabbit consumer started (lecture_id=%d queue=%s)", lectureID, queue)

	// Отслеживаем закрытие соединения/канала
	conn_closed := make(chan *amqp.Error, 1)
	ch_closed := make(chan *amqp.Error, 1)
	conn.NotifyClose(conn_closed)
	ch.NotifyClose(ch_closed)

	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-msgs:
			if !ok {
				return amqp.ErrClosed
			}
			if err := handleDelivery(ctx, msg, lectureID, hub.RecordObservation); err != nil {
				// Closing the channel requeues this unacknowledged delivery.
				return err
			}

		case err := <-conn_closed:
			if err != nil {
				return err
			}
			return amqp.ErrClosed

		case err := <-ch_closed:
			if err != nil {
				return err
			}
			return amqp.ErrClosed
		}
	}
}

type recognitionResult struct {
	LectureID  int64           `json:"lecture_id"`
	RunID      string          `json:"run_id"`
	RequestID  string          `json:"request_id"`
	PersonID   json.RawMessage `json:"person_id"`
	ObservedAt time.Time       `json:"observed_at"`
	End        bool            `json:"end"`
	Status     string          `json:"status"`
	Outcome    string          `json:"outcome"`
}

// A nil observation is a valid control message or a recognition without a match.
func decodeObservation(msg amqp.Delivery, lectureID int64) (*domain.LectureVisit, error) {
	var result recognitionResult
	if err := json.Unmarshal(msg.Body, &result); err != nil {
		return nil, err
	}
	if result.LectureID != lectureID && !(result.End && result.LectureID == 0) {
		return nil, errors.New("invalid lecture_id")
	}
	if result.RunID != "" {
		var runID pgtype.UUID
		if runID.Scan(result.RunID) != nil || !runID.Valid || runID.String() != result.RunID {
			return nil, errors.New("invalid run_id")
		}
	}
	if result.RunID != "" && msg.MessageId != "" && result.RequestID != "" && result.RequestID != msg.MessageId {
		return nil, errors.New("mismatched request_id")
	}
	// The manager owns the shared subscription. One run's end marker cannot
	// stop delivery of pending results or results from another run.
	if result.End {
		return nil, nil
	}

	var personID string
	if result.PersonID != nil {
		if err := json.Unmarshal(result.PersonID, &personID); err != nil {
			return nil, err
		}
	}
	outcome := result.Outcome
	if outcome == "" {
		outcome = result.Status
	}
	if outcome == "no_match" || outcome == "no_face" {
		if personID != "" {
			return nil, errors.New("no-match result contains a person_id")
		}
		return nil, nil
	}
	// Older producers used an explicit null or empty person_id for no match.
	if personID == "" && result.PersonID != nil && outcome == "" {
		return nil, nil
	}
	if strings.TrimSpace(personID) == "" || strings.ContainsRune(personID, 0) {
		return nil, errors.New("invalid person_id")
	}
	if result.RequestID == "" {
		result.RequestID = msg.MessageId
	}
	if (result.RunID != "" && strings.TrimSpace(result.RequestID) == "") || strings.ContainsRune(result.RequestID, 0) {
		return nil, errors.New("invalid request_id")
	}
	if result.ObservedAt.IsZero() {
		result.ObservedAt = msg.Timestamp
	}
	if result.ObservedAt.IsZero() {
		result.ObservedAt = time.Now()
	}
	return &domain.LectureVisit{
		LectureID: lectureID, RunID: result.RunID, UserID: personID, RequestID: result.RequestID, Date: result.ObservedAt,
	}, nil
}

// A broken payload is attributable only when the independent envelope fields
// agree. The repository also verifies that this exact run belongs to the queue's
// lecture. Never borrow the active run to repair a damaged message.
func invalidResultKey(msg amqp.Delivery, lectureID int64) *domain.LectureVisit {
	var key struct {
		LectureID int64  `json:"lecture_id"`
		RunID     string `json:"run_id"`
		RequestID string `json:"request_id"`
	}
	var id pgtype.UUID
	if json.Unmarshal(msg.Body, &key) != nil || key.LectureID != lectureID ||
		id.Scan(key.RunID) != nil || !id.Valid || id.String() != key.RunID ||
		(msg.MessageId != "" && key.RequestID != "" && key.RequestID != msg.MessageId) {
		return nil
	}
	if key.RequestID == "" {
		key.RequestID = msg.MessageId
	}
	if strings.TrimSpace(key.RequestID) == "" || strings.ContainsRune(key.RequestID, 0) {
		return nil
	}
	return &domain.LectureVisit{LectureID: lectureID, RunID: key.RunID, RequestID: key.RequestID, InvalidResult: true}
}

func handleDelivery(ctx context.Context, msg amqp.Delivery, lectureID int64, record func(context.Context, domain.LectureVisit) error) error {
	visit, err := decodeObservation(msg, lectureID)
	if err != nil {
		visit = invalidResultKey(msg, lectureID)
		if visit == nil {
			slog.Warn("recognition_invalid", "lecture_id", lectureID, "error_type", fmt.Sprintf("%T", err))
			return msg.Reject(false)
		}
	}
	if visit == nil {
		return msg.Ack(false)
	}
	slog.Info("recognition_received", "service", "backend", "event", "recognition_received",
		"lecture_id", lectureID, "run_id", visit.RunID, "request_id", visit.RequestID, "person_id", visit.UserID, "bytes", len(msg.Body))

	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := record(writeCtx, *visit); err != nil {
		if errors.Is(err, domain.ErrInvalidObservationRun) {
			slog.Warn("recognition_invalid", "lecture_id", lectureID, "request_id", visit.RequestID, "error", err)
			return msg.Reject(false)
		}
		// A SQLSTATE alone never proves that a terminal decision was saved.
		// Leave the delivery unacknowledged on every ambiguous persistence error.
		return err
	}

	if err := msg.Ack(false); err != nil {
		return err
	}
	slog.Info("recognition_acked", "service", "backend", "event", "recognition_acked",
		"lecture_id", lectureID, "run_id", visit.RunID, "request_id", visit.RequestID, "person_id", visit.UserID)
	return nil
}
