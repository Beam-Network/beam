package sessiontest

import (
	"context"
	"sync"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/vmihailenco/msgpack/v5"
)

type Request struct {
	Subject string
	Payload map[string]any
}

type Subscription struct {
	Subject      string
	Unsubscribed bool
}

type FakeConn struct {
	Reply func(messageType string) map[string]any

	RequestErr func(messageType string) error

	FlushErr error

	mu               sync.Mutex
	subscriptions    []*Subscription
	flushHasDeadline bool
	requests         []Request
	published        []Request
}

func ReplyType(messageType string) string {
	if messageType == "set_ready" {
		return "ready_state"
	}
	return messageType + "_ack"
}

func Replies(overrides map[string]map[string]any) func(string) map[string]any {
	return func(messageType string) map[string]any {
		if reply, ok := overrides[messageType]; ok {
			return reply
		}
		reply := map[string]any{"type": ReplyType(messageType)}
		if messageType == "capability_update" {
			reply["accepted"] = true
		}
		return reply
	}
}

func (connection *FakeConn) ChanSubscribe(subject string, _ chan *nats.Msg) (func() error, error) {
	subscription := &Subscription{Subject: subject}
	connection.mu.Lock()
	connection.subscriptions = append(connection.subscriptions, subscription)
	connection.mu.Unlock()
	return func() error {
		connection.mu.Lock()
		defer connection.mu.Unlock()
		subscription.Unsubscribed = true
		return nil
	}, nil
}

func (connection *FakeConn) FlushWithContext(ctx context.Context) error {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	_, connection.flushHasDeadline = ctx.Deadline()
	return connection.FlushErr
}

func (connection *FakeConn) RequestWithContext(_ context.Context, subject string, payload []byte) (*nats.Msg, error) {
	var request map[string]any
	if err := msgpack.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	connection.mu.Lock()
	connection.requests = append(connection.requests, Request{Subject: subject, Payload: request})
	connection.mu.Unlock()
	messageType, _ := request["type"].(string)
	if connection.RequestErr != nil {
		if err := connection.RequestErr(messageType); err != nil {
			return nil, err
		}
	}
	response := map[string]any{"type": ReplyType(messageType)}
	if messageType == "capability_update" {
		response["accepted"] = true
	}
	if connection.Reply != nil {
		response = connection.Reply(messageType)
	}
	encoded, err := msgpack.Marshal(response)
	if err != nil {
		return nil, err
	}
	return &nats.Msg{Data: encoded}, nil
}

func (connection *FakeConn) Publish(subject string, payload []byte) error {
	var message map[string]any
	if err := msgpack.Unmarshal(payload, &message); err != nil {
		return err
	}
	connection.mu.Lock()
	defer connection.mu.Unlock()
	connection.published = append(connection.published, Request{Subject: subject, Payload: message})
	return nil
}

func (connection *FakeConn) Requests() []Request {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return append([]Request(nil), connection.requests...)
}

func (connection *FakeConn) Count(messageType string) int {
	count := 0
	for _, request := range connection.Requests() {
		if request.Payload["type"] == messageType {
			count++
		}
	}
	return count
}

func (connection *FakeConn) Published() []Request {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return append([]Request(nil), connection.published...)
}

func (connection *FakeConn) Subscriptions() []Subscription {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	subscriptions := make([]Subscription, 0, len(connection.subscriptions))
	for _, subscription := range connection.subscriptions {
		subscriptions = append(subscriptions, *subscription)
	}
	return subscriptions
}

func (connection *FakeConn) Subjects() []string {
	var subjects []string
	for _, subscription := range connection.Subscriptions() {
		subjects = append(subjects, subscription.Subject)
	}
	return subjects
}

func (connection *FakeConn) FlushHadDeadline() bool {
	connection.mu.Lock()
	defer connection.mu.Unlock()
	return connection.flushHasDeadline
}

func Payload(t testing.TB, payload map[string]any) []byte {
	t.Helper()
	encoded, err := msgpack.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
