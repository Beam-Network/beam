package ingest

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"testing"

	"github.com/bluenviron/gortmplib/pkg/liberrors"
)

func TestDisconnectReasonCleanRTMPUnpublishIsEnded(t *testing.T) {
	if got := disconnectReason(liberrors.ErrReaderUnpublished{}); got != "ended" {
		t.Fatalf("RTMP unpublish: reason %q, want ended", got)
	}
	if got := disconnectReason(fmt.Errorf("read: %w", liberrors.ErrReaderUnpublished{})); got != "ended" {
		t.Fatalf("wrapped RTMP unpublish: reason %q, want ended", got)
	}
}

func TestDisconnectReason(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"no error", nil, "ended"},
		{"end of stream", io.EOF, "ended"},
		{"closed socket", net.ErrClosed, "ended"},
		{"read deadline", os.ErrDeadlineExceeded, "timeout"},
		{"broken connection", errors.New("connection reset by peer"), "timeout"},
	} {
		if got := disconnectReason(test.err); got != test.want {
			t.Errorf("%s: reason %q, want %q", test.name, got, test.want)
		}
	}
}
