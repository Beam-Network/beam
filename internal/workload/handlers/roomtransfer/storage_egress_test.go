package roomtransfer

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestStorageClientRefusesNonPublicAddresses(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	client := storageHTTPClient()
	client.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	if response, err := client.Get(server.URL + "/object"); err == nil {
		response.Body.Close()
		t.Fatal("storage client reached a loopback address")
	}
	if hits.Load() != 0 {
		t.Fatalf("loopback server received %d requests", hits.Load())
	}
}
