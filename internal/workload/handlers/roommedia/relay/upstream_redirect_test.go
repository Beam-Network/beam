package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUpstreamClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer elsewhere.Close()
	parent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/target", http.StatusTemporaryRedirect)
	}))
	defer parent.Close()
	response, err := (&upstream{}).httpClient().Post(parent.URL, "application/sdp", strings.NewReader("offer"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect || hits.Load() != 0 {
		t.Fatalf("status=%d redirect target hits=%d", response.StatusCode, hits.Load())
	}
}
