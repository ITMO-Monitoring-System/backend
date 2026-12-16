package rabbit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestStopDuringBrokerHandshake(t *testing.T) {
	// TCP accepts, but never returns an AMQP greeting.
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		StartConsumerWithStatus(ctx, "amqp://"+listener.Addr().String()+"/", "test", 7, nil, func(ready bool) {
			if ready {
				t.Error("handshake reported as subscription")
			}
		})
	}()
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt the stalled handshake")
	}
}

func TestCleanupBetweenDeclarationAndConsume(t *testing.T) {
	broker := os.Getenv("ITMO_TEST_DRAIN_AMQP_URL")
	if broker == "" {
		t.Skip("set ITMO_TEST_DRAIN_AMQP_URL to a disposable RabbitMQ broker")
	}
	conn, err := amqp.Dial(broker)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	open := func() *amqp.Channel {
		t.Helper()
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	q := resultQueue{name: fmt.Sprintf("itmo.test.early-cleanup.%d", time.Now().UnixNano())}
	cleanup := open()
	defer cleanup.QueueDelete(q.name, false, false, false)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := q.declare(canceled, open()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled declaration: %v", err)
	}
	ch := open()
	if err := q.declare(t.Context(), ch); err != nil {
		t.Fatal(err)
	}
	// Declaration succeeded but this channel never reached basic.consume-ok.
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cleanup.QueueDelete(q.name, false, false, false); err != nil {
		t.Fatal(err)
	}
	var missing *amqp.Error
	err = q.declare(t.Context(), open())
	if !errors.As(err, &missing) || missing.Code != amqp.NotFound {
		t.Fatalf("reconnect after cleanup must leave queue absent: %v", err)
	}
}
