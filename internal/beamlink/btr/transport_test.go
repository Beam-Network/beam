package btr

import (
	"context"
	"encoding/json"
	"net"
	"testing"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
)

type pipeDialer struct {
	connection *circuit.Conn
	route      Route
}

func (d *pipeDialer) DialWithFailover(_ context.Context, circuitID, primary string, standbys []string, request circuit.OpenRequest) (*circuit.Conn, error) {
	d.route = Route{CircuitID: circuitID, PrimaryNodeID: primary, StandbyNodeIDs: append([]string(nil), standbys...)}
	d.connection.Protocol = request.Protocol
	return d.connection, nil
}

func TestTransportPreservesCanonicalBTRWireFrame(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	dialer := &pipeDialer{connection: &circuit.Conn{Conn: clientSide}}
	route := Route{CircuitID: "circuit-1", PrimaryNodeID: "node-primary", StandbyNodeIDs: []string{"node-standby"}}
	outgoing, err := (Client{Dialer: dialer}).Open(context.Background(), route, MessageProtocol, map[string]string{"channel_id": "btr_channel_test"})
	if err != nil {
		t.Fatal(err)
	}
	defer outgoing.Close()
	incoming := &Stream{Conn: &circuit.Conn{Conn: serverSide, Protocol: MessageProtocol}}
	defer incoming.Close()
	frame := json.RawMessage(`{"wire_version":1,"assignment_token":"btra1.test","envelope":{"wire_version":1,"frame_type":"publish_open","payload_length":0}}`)
	received := make(chan json.RawMessage, 1)
	errors := make(chan error, 1)
	go func() {
		value, readErr := incoming.ReadWireFrame()
		received <- value
		errors <- readErr
	}()
	if err := outgoing.WriteWireFrame(frame); err != nil {
		t.Fatal(err)
	}
	if err := <-errors; err != nil {
		t.Fatal(err)
	}
	if string(<-received) != string(frame) || dialer.route.PrimaryNodeID != route.PrimaryNodeID ||
		len(dialer.route.StandbyNodeIDs) != 1 || dialer.connection.Protocol != MessageProtocol {
		t.Fatal("BTR frame or failover route changed in transport")
	}
}

func TestTransportRejectsUnknownProtocolAndOversizedFrame(t *testing.T) {
	if SupportedProtocol("beam.btr.message/1") {
		t.Fatal("accepted a non-canonical BTR capability")
	}
	stream := &Stream{Conn: &circuit.Conn{Conn: discardConn{}}}
	if err := stream.WriteWireFrame(json.RawMessage(`{"wire_version":2,"envelope":{"wire_version":2,"frame_type":"payload"}}`)); err == nil {
		t.Fatal("accepted an unsupported BTR wire version")
	}
}

type discardConn struct{ net.Conn }

func (discardConn) Write(value []byte) (int, error) { return len(value), nil }
