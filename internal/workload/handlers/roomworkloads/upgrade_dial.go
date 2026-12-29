package roomworkloads

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/workload/handlers/workertls"
)

func DialUpgrade(ctx context.Context, baseURL, path, certSHA256, upgrade, token string, headers map[string]string) (net.Conn, error) {
	endpoint, err := url.Parse(strings.TrimRight(baseURL, "/") + "/v1/" + path)
	if err != nil || endpoint.Scheme != "https" {
		return nil, errors.New("an upgrade needs an https base URL")
	}
	pin, err := hex.DecodeString(certSHA256)
	if err != nil || len(pin) != sha256.Size {
		return nil, errors.New("an upgrade needs the listener's certificate digest")
	}
	config := &tls.Config{ServerName: workertls.ServerName(certSHA256), MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			digest := sha256.Sum256(state.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(digest[:], pin) != 1 {
				return errors.New("the certificate is not the pinned one")
			}
			return nil
		}}
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: config}
	conn, err := dialer.DialContext(ctx, "tcp", endpoint.Host)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	request, _ := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", upgrade)
	request.Header.Set("Authorization", "Bearer "+token)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	if err := request.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("upgrade to %s refused: %s", upgrade, response.Status)
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufferedUpgrade{Conn: conn, reader: reader}, nil
}

type bufferedUpgrade struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedUpgrade) Read(p []byte) (int, error) { return c.reader.Read(p) }
