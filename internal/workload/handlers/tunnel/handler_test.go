package tunnel

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestHTTPHandlerRunsAuthenticatedReverseProxyUntilLeaseCancellation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		_, _ = response.Write([]byte("upstream:" + request.URL.Path))
	}))
	defer upstream.Close()
	handler := NewHTTPHandler(Config{})
	spec := tunnelSpec(t, domain.KindTunnelHTTP, contracts.TunnelAssignment{
		TunnelID: "tunnel-1", Protocol: "http", ListenAddress: "127.0.0.1:0",
		Target: upstream.URL, IngressToken: "assignment-secret",
	}, []string{upstream.URL})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan domain.Result, 1)
	errors := make(chan error, 1)
	go func() {
		result, err := handler.Execute(ctx, spec)
		done <- result
		errors <- err
	}()
	activation := waitActivation(t, handler, spec.Key())
	request, _ := http.NewRequest(http.MethodGet, "http://"+activation.Address+"/hello", nil)
	request.Header.Set("Authorization", "Bearer assignment-secret")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if string(body) != "upstream:/hello" {
		t.Fatalf("unexpected proxy body %q", body)
	}
	cancel()
	result := <-done
	if err := <-errors; err != nil {
		t.Fatal(err)
	}
	if result.Outputs["requests"] != "1" {
		t.Fatalf("unexpected tunnel result: %+v", result)
	}
}

func TestTCPHandlerForwardsAuthenticatedStream(t *testing.T) {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	go func() {
		connection, err := upstream.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		_, _ = io.Copy(connection, connection)
	}()
	handler := NewTCPHandler(Config{})
	spec := tunnelSpec(t, domain.KindTunnelTCP, contracts.TunnelAssignment{
		TunnelID: "tunnel-2", Protocol: "tcp", ListenAddress: "127.0.0.1:0",
		Target: upstream.Addr().String(), IngressToken: "tcp-secret",
	}, []string{upstream.Addr().String()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := handler.Execute(ctx, spec); done <- err }()
	activation := waitActivation(t, handler, spec.Key())
	connection, err := net.Dial("tcp", activation.Address)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = connection.Write([]byte("tcp-secret\nhello"))
	_ = connection.SetReadDeadline(time.Now().Add(time.Second))
	buffer := make([]byte, 5)
	if _, err := io.ReadFull(connection, buffer); err != nil {
		t.Fatal(err)
	}
	if string(buffer) != "hello" {
		t.Fatalf("unexpected TCP echo %q", buffer)
	}
	connection.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func tunnelSpec(t *testing.T, kind domain.Kind, assignment contracts.TunnelAssignment, targets []string) domain.Spec {
	t.Helper()
	payload, err := json.Marshal(assignment)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Spec{
		WorkloadID: assignment.TunnelID, AttemptID: "assignment-1", Kind: kind,
		Payload: payload, Security: domain.SecurityPolicy{NetworkTargets: targets},
	}
}

func waitActivation(t *testing.T, handler *Handler, key string) Activation {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if activation, ok := handler.Activation(key); ok {
			return activation
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("tunnel %s did not activate", strings.TrimSpace(key))
	return Activation{}
}
