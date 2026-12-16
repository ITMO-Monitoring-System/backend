package rabbit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"

	"monitoring_backend/internal/domain"
)

type brokerActions struct {
	calls []string
	err   error
}

func (b *brokerActions) Ack(tag uint64, multiple bool) error {
	b.calls = append(b.calls, fmt.Sprintf("ack %d %t", tag, multiple))
	return b.err
}

func (b *brokerActions) Reject(tag uint64, requeue bool) error {
	b.calls = append(b.calls, fmt.Sprintf("reject %d %t", tag, requeue))
	return b.err
}

func (b *brokerActions) Nack(tag uint64, multiple, requeue bool) error {
	panic("unexpected Nack")
}

func TestHandleDelivery(t *testing.T) {
	const runID = "3527f097-3231-4513-abbf-4abdd9d25a5b"
	const match = `{"lecture_id":7,"run_id":"` + runID + `","person_id":"user","request_id":"req","observed_at":"2026-11-19T12:34:56Z"}`
	for _, tt := range []struct {
		name      string
		body      string
		storeErr  error
		brokerErr error
		wantCalls []string
		wantErr   bool
	}{
		{name: "commit before ack", body: match, wantCalls: []string{"record", "ack 8 false"}},
		{name: "lost ack", body: match, brokerErr: amqp.ErrClosed, wantCalls: []string{"record", "ack 8 false"}, wantErr: true},
		{name: "temporary transaction failure", body: match, storeErr: &pgconn.PgError{Code: "40001"}, wantCalls: []string{"record"}, wantErr: true},
		{name: "network failure", body: match, storeErr: errors.New("connection closed"), wantCalls: []string{"record"}, wantErr: true},
		{name: "ambiguous legacy run", body: match, storeErr: domain.ErrInvalidObservationRun, wantCalls: []string{"record", "reject 8 false"}},
		{name: "unregistered run", body: match, storeErr: pgx.ErrNoRows, wantCalls: []string{"record"}, wantErr: true},
		{name: "unconfirmed 23503", body: match, storeErr: &pgconn.PgError{Code: "23503"}, wantCalls: []string{"record"}, wantErr: true},
		{name: "unconfirmed 22021", body: match, storeErr: &pgconn.PgError{Code: "22021"}, wantCalls: []string{"record"}, wantErr: true},
		{name: "end of single run", body: `{"end":true}`, wantCalls: []string{"ack 8 false"}},
		{name: "explicit unmatched", body: `{"lecture_id":7,"status":"no_match"}`, wantCalls: []string{"ack 8 false"}},
		{name: "explicit no face", body: `{"lecture_id":7,"outcome":"no_face"}`, wantCalls: []string{"ack 8 false"}},
		{name: "legacy no match", body: `{"lecture_id":7,"person_id":null}`, wantCalls: []string{"ack 8 false"}},
		{name: "legacy empty person", body: `{"lecture_id":7,"person_id":""}`, wantCalls: []string{"ack 8 false"}},
		{name: "malformed json", body: `{`, wantCalls: []string{"reject 8 false"}},
		{name: "empty object", body: `{}`, wantCalls: []string{"reject 8 false"}},
		{name: "no observation", body: `{"lecture_id":7}`, wantCalls: []string{"reject 8 false"}},
		{name: "failed recognition", body: `{"lecture_id":7,"person_id":null,"status":"error"}`, wantCalls: []string{"reject 8 false"}},
		{name: "invalid person", body: `{"lecture_id":7,"person_id":"a\u0000b"}`, wantCalls: []string{"reject 8 false"}},
		{name: "mismatched lecture", body: `{"lecture_id":3,"person_id":"u"}`, wantCalls: []string{"reject 8 false"}},
		{name: "invalid uuid", body: `{"lecture_id":7,"run_id":"bad","request_id":"req","person_id":"u"}`, wantCalls: []string{"reject 8 false"}},
		{name: "no stable request", body: `{"lecture_id":7,"run_id":"` + runID + `","person_id":"u"}`, wantCalls: []string{"reject 8 false"}},
		{name: "lost reject", body: `null`, brokerErr: amqp.ErrClosed, wantCalls: []string{"reject 8 false"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			broker := &brokerActions{err: tt.brokerErr}
			msg := amqp.Delivery{Acknowledger: broker, DeliveryTag: 8, Body: []byte(tt.body)}
			err := handleDelivery(t.Context(), msg, 7, func(ctx context.Context, visit domain.LectureVisit) error {
				broker.calls = append(broker.calls, "record")
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("write has no timeout")
				}
				if visit.LectureID != 7 || visit.RunID != runID || visit.RequestID != "req" || visit.UserID != "user" ||
					!visit.Date.Equal(time.Date(2026, 11, 19, 12, 34, 56, 0, time.UTC)) {
					t.Fatalf("unexpected observation: %+v", visit)
				}
				return tt.storeErr
			})
			if (err != nil) != tt.wantErr || !slices.Equal(broker.calls, tt.wantCalls) {
				t.Errorf("err=%v calls=%v, want error=%t calls=%v", err, broker.calls, tt.wantErr, tt.wantCalls)
			}
		})
	}
}

func TestLegacyDeliveryIdentity(t *testing.T) {
	for _, tt := range []struct{ requestID, messageID, want string }{
		{"producer", "broker", "producer"},
		{"", "broker", "broker"},
		{"", "", ""},
	} {
		publishedAt := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
		msg := amqp.Delivery{MessageId: tt.messageID, Timestamp: publishedAt, Body: []byte(fmt.Sprintf(
			`{"lecture_id":7,"person_id":"student","request_id":%q}`, tt.requestID))}
		visit, err := decodeObservation(msg, 7)
		if err != nil || visit == nil || visit.RequestID != tt.want || !visit.Date.Equal(publishedAt) {
			t.Errorf("request=%q message_id=%q: visit=%+v err=%v", tt.requestID, tt.messageID, visit, err)
		}
	}
}

func TestInvalidResultRequiresCheckedKeyAndDurableDecision(t *testing.T) {
	const run = "3527f097-3231-4513-abbf-4abdd9d25a5b"
	body := func(id int, run string) []byte {
		return []byte(fmt.Sprintf(`{"lecture_id":%d,"run_id":%q,"person_id":27,"request_id":"r"}`, id, run))
	}
	for _, tc := range []struct {
		name      string
		body      []byte
		messageID string
		failure   bool
		calls     []string
	}{
		{"attributed", body(1, run), "r", false, []string{"record", "ack 2 false"}},
		{"cannot persist", body(1, run), "r", true, []string{"record"}},
		{"wrong lecture", body(2, run), "r", false, []string{"reject 2 false"}},
		{"wrong message id", body(1, run), "other", false, []string{"reject 2 false"}},
		{"bad run", body(1, "bad"), "r", false, []string{"reject 2 false"}},
		{"bad json", []byte("{"), "r", false, []string{"reject 2 false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker := &brokerActions{}
			msg := amqp.Delivery{Acknowledger: broker, DeliveryTag: 2, MessageId: tc.messageID, Body: tc.body}
			err := handleDelivery(t.Context(), msg, 1, func(_ context.Context, v domain.LectureVisit) error {
				if !v.InvalidResult || v.RunID != run || v.RequestID != "r" || v.LectureID != 1 {
					t.Fatalf("bad key %+v", v)
				}
				broker.calls = append(broker.calls, "record")
				if tc.failure {
					return errors.New("unconfirmed")
				}
				return nil
			})
			if (err != nil) != tc.failure || !slices.Equal(tc.calls, broker.calls) {
				t.Fatalf("calls=%v err=%v", broker.calls, err)
			}
		})
	}
}
