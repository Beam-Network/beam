package runs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
)

func LoadOrCreateRunLogKey(path string) (ed25519.PrivateKey, error) {
	if data, err := os.ReadFile(path); err == nil {
		seed, decodeErr := hex.DecodeString(strings.TrimSpace(string(data)))
		if decodeErr != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("run-log key %s is not a hex Ed25519 seed", path)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(hex.EncodeToString(seed)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func (r *RunConnector) publish(messageType string, message any) {
	data, err := runcontrol.Encode(message)
	if err != nil {
		log.Printf("encode run plane %s: %v", messageType, err)
		return
	}
	if r.publisher != nil {
		r.publisher(messageType, data)
		return
	}
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		log.Printf("publish run plane %s: no session", messageType)
		return
	}
	if err := conn.Publish(r.subject("orch", messageType), data); err != nil {
		log.Printf("publish run plane %s: %v", messageType, err)
	}
}

func (r *RunConnector) request(ctx context.Context, messageType string, message any) (any, error) {
	data, err := runcontrol.Encode(message)
	if err != nil {
		return nil, err
	}
	var header struct {
		MessageID string `json:"message_id"`
	}
	encoded, _ := json.Marshal(message)
	_ = json.Unmarshal(encoded, &header)
	if r.requester != nil {
		return r.requester(ctx, messageType, message)
	}
	acks := make(chan any, 1)
	r.mu.Lock()
	conn := r.conn
	r.waiters[header.MessageID] = actionWaiter{ackType: messageType + "_ack", acks: acks}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.waiters, header.MessageID)
		r.mu.Unlock()
	}()
	if conn == nil {
		return nil, errors.New("run plane is not connected")
	}
	deadline := time.NewTimer(actionAckDeadline)
	defer deadline.Stop()
	resend := time.NewTicker(actionResendInterval)
	defer resend.Stop()
	for {
		if err := conn.Publish(r.subject("orch", messageType), data); err != nil {
			return nil, err
		}
		select {
		case value := <-acks:
			return value, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("%s %s not acknowledged", messageType, header.MessageID)
		case <-resend.C:
		}
	}
}

func runHeader(messageType string) runcontrol.Header {
	return runcontrol.Header{Type: messageType, SchemaVersion: runcontrol.RunOrchSchemaVersion, MessageID: newMessageID()}
}

func (r *RunConnector) seatAck(ackedMessageID, runID, seatID *string, code, detail string) runcontrol.SeatAck {
	ack := runcontrol.SeatAck{Type: "seat_ack", SchemaVersion: runcontrol.MemberHostSchemaVersion, MessageID: newMessageID(),
		AckedMessageID: ackedMessageID, RunID: runID, SeatID: seatID, Accepted: code == ""}
	if code != "" {
		text := clip(detail, 256)
		ack.Error = &runcontrol.Failure{Code: code, Detail: &text}
	}
	return ack
}

func (r *RunConnector) taskAck(ackedMessageID, runID, seatID, invocationID *string, code, detail string) runcontrol.TaskAck {
	ack := runcontrol.TaskAck{Type: "task_ack", SchemaVersion: runcontrol.MemberHostSchemaVersion, MessageID: newMessageID(),
		AckedMessageID: ackedMessageID, RunID: runID, SeatID: seatID, InvocationID: invocationID, Accepted: code == ""}
	if code != "" {
		text := clip(detail, 256)
		ack.Error = &runcontrol.Failure{Code: code, Detail: &text}
	}
	return ack
}

func (r *RunConnector) runKeys(ctx context.Context) {
	ticker := time.NewTicker(runKeyRefresh)
	defer ticker.Stop()
	for {
		func() {
			defer r.contain("run_keys")
			if err := r.registerKey(ctx); err != nil && ctx.Err() == nil {
				log.Printf("register run-log key: %v", err)
			}
		}()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *RunConnector) registerKey(ctx context.Context) error {
	value, err := r.request(ctx, "run_key_register", runcontrol.RunKeyRegister{Header: runHeader("run_key_register"),
		KeyID: r.keyID, PublicKey: runcontrol.PublicKeyBase64(r.key.Public().(ed25519.PublicKey)),
		NotAfter: timestamp(time.Now().Add(runKeyValidity))})
	if err != nil {
		return err
	}
	if ack := value.(*runcontrol.RunKeyRegisterAck); !ack.Accepted {
		return fmt.Errorf("run-log key refused: %s", ack.Error.Code)
	}
	return nil
}
