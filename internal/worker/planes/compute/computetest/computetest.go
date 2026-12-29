package computetest

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
)

type ServeMediaClient struct {
	BaseURL, Fingerprint, SeatID, Ticket string
}

func (c ServeMediaClient) TLSConfig() *tls.Config {
	fingerprint := c.Fingerprint
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		ServerName: fingerprint[:32] + "." + fingerprint[32:] + ".room-worker.invalid",

		NextProtos: []string{"h2", "http/1.1"},
		VerifyConnection: func(state tls.ConnectionState) error {
			digest := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(digest[:]) != fingerprint {
				return fmt.Errorf("certificate pin mismatch")
			}
			return nil
		}}
}

func (c ServeMediaClient) URL(path string) string {
	return strings.TrimRight(c.BaseURL, "/") + "/v1/serve-sessions/" + url.PathEscape(c.SeatID) + path
}

func (c ServeMediaClient) OpenStream(t *testing.T, attachmentID, ticket string, upgrade bool) (*http.Response, io.ReadWriteCloser) {
	t.Helper()
	parsed, _ := url.Parse(c.BaseURL)
	conn, err := tls.Dial("tcp", parsed.Host, c.TLSConfig())
	if err != nil {
		t.Fatal(err)
	}
	if protocol := conn.ConnectionState().NegotiatedProtocol; protocol == "h2" {
		t.Fatalf("the Worker's listener negotiated %s", protocol)
	}
	request, _ := http.NewRequest(http.MethodGet, c.URL("/media/"+attachmentID), nil)
	if ticket != "" {
		request.Header.Set("Authorization", "Bearer "+ticket)
	}
	if upgrade {
		request.Header.Set("Connection", "Upgrade")
		request.Header.Set("Upgrade", modelserve.MediaLinkUpgrade)
	}
	if err := request.Write(conn); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(response.Body)
		_ = conn.Close()
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	}
	return response, &readerConn{Conn: conn, reader: reader}
}

type readerConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *readerConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (c ServeMediaClient) HTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: c.TLSConfig()}}
}

type OpLines struct {
	Status int
	mu     sync.Mutex
	lines  []map[string]any
	Done   chan struct{}
}

func (o *OpLines) All() []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]map[string]any(nil), o.lines...)
}

func (o *OpLines) Last() map[string]any {
	lines := o.All()
	if len(lines) == 0 {
		return nil
	}
	return lines[len(lines)-1]
}

func (o *OpLines) Wait(t *testing.T, within time.Duration) map[string]any {
	t.Helper()
	select {
	case <-o.Done:
	case <-time.After(within):
		t.Fatalf("the operation did not end within %s: %v", within, o.All())
	}
	return o.Last()
}

func (c ServeMediaClient) Op(t *testing.T, operation string, payload any) *OpLines {
	t.Helper()
	body, _ := json.Marshal(payload)
	request, _ := http.NewRequest(http.MethodPost, c.URL("/ops/"+operation), bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+c.Ticket)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.HTTPClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	lines := &OpLines{Status: response.StatusCode, Done: make(chan struct{})}
	go func() {
		defer close(lines.Done)
		defer response.Body.Close()
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		for scanner.Scan() {
			var line map[string]any
			if json.Unmarshal(scanner.Bytes(), &line) == nil {
				lines.mu.Lock()
				lines.lines = append(lines.lines, line)
				lines.mu.Unlock()
			}
		}
	}()
	return lines
}

func (c ServeMediaClient) Status(t *testing.T) map[string]any {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, c.URL("/status"), nil)
	request.Header.Set("Authorization", "Bearer "+c.Ticket)
	response, err := c.HTTPClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(response.Body).Decode(&body)
	return body
}

func ShortScratch(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "bsm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	resolved, _ := filepath.EvalSymlinks(directory)
	return resolved
}

func NewDirectServer(t *testing.T) *roomworkloads.DirectServer {
	t.Helper()
	direct := roomworkloads.NewDirectServer(roomworkloads.DirectServerConfig{ListenAddress: "127.0.0.1:0", AdvertiseURL: "https://127.0.0.1:{port}"})
	if err := direct.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close() })
	return direct
}

type DirectoryServer struct {
	server *httptest.Server

	mu      sync.Mutex
	objects map[string][]byte
	served  map[string]int
}

func NewDirectoryServer(t *testing.T) *DirectoryServer {
	t.Helper()
	d := &DirectoryServer{objects: map[string][]byte{}, served: map[string]int{}}
	d.server = httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		digest := path.Base(request.URL.Path)
		d.mu.Lock()
		data, found := d.objects[digest]
		d.served[digest]++
		d.mu.Unlock()
		if !found || request.URL.Query().Get("token") != "directory-token" {
			http.NotFound(response, request)
			return
		}
		response.Header().Set("Content-Type", runcontrol.DirectoryMediaType)
		_, _ = response.Write(data)
	}))
	t.Cleanup(d.server.Close)
	return d
}

func (d *DirectoryServer) Put(t *testing.T, runID string, directory any) map[string]any {
	t.Helper()
	data := DirectoryJCS(t, directory)
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	d.mu.Lock()
	d.objects[digest] = data
	d.mu.Unlock()
	return map[string]any{"sha256": digest, "size_bytes": len(data), "media_type": runcontrol.DirectoryMediaType,
		"url": d.server.URL + "/runs/" + runID + "/directories/" + digest + "?token=directory-token"}
}

func (d *DirectoryServer) Replace(ref map[string]any, data []byte) {
	d.mu.Lock()
	d.objects[ref["sha256"].(string)] = data
	d.mu.Unlock()
}

func (d *DirectoryServer) Requests(ref map[string]any) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.served[ref["sha256"].(string)]
}

func TLSToken(t *testing.T) string {
	t.Helper()
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(value)
}

func TLSDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func WaitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func DirectoryJCS(t *testing.T, directory any) []byte {
	t.Helper()
	encoded, err := json.Marshal(directory)
	if err != nil {
		t.Fatal(err)
	}
	data, err := runcontrol.JCS(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (c ServeMediaClient) Put(t *testing.T, dataset string, body io.Reader, size int64, headers map[string]string) *http.Response {
	t.Helper()
	request, _ := http.NewRequest(http.MethodPut, c.URL("/datasets/"+dataset), body)
	request.ContentLength = size
	request.Header.Set("Authorization", "Bearer "+c.Ticket)
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := c.HTTPClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}
