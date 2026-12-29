package sfu

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestOneAddressJoinsWithManyTokens(t *testing.T) {
	h := newRTCHarness(t, time.Minute)
	ice := func(token string) int {
		request, _ := http.NewRequest(http.MethodGet, h.server.URL+"/v1/rtc/msn_test/ice", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	for participant := range 120 {
		if status := ice(h.token(fmt.Sprintf("guest-%d", participant))); status != http.StatusOK {
			t.Fatalf("participant %d: %d", participant, status)
		}
	}

	token := h.token("greedy")
	refused := false
	for range 60 {
		refused = refused || ice(token) == http.StatusTooManyRequests
	}
	if !refused {
		t.Fatal("one token was never limited")
	}

	refused = false
	for range 60 {
		refused = refused || ice("forged") == http.StatusTooManyRequests
	}
	if !refused {
		t.Fatal("forged tokens were never limited")
	}
}
