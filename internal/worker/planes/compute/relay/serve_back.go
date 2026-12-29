package relay

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Beam-Network/beam/internal/worker/planes/compute/lanes"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
	"github.com/Beam-Network/beam/internal/workload/domain"
	"github.com/Beam-Network/beam/internal/workload/handlers/roomworkloads"
	workloadprogress "github.com/Beam-Network/beam/internal/workload/progress"
)

var (
	serveBackIdle = 4

	serveBackRecycle = 5 * time.Minute

	serveBackDown = 30 * time.Second

	serveBackNamesCheck = 200 * time.Millisecond
)

type RelayedServer interface {
	SetRelayBase(baseURL string) func()
	Attach(kindPath, id string, handler roomworkloads.MountHandler) func()
	Feed(conn net.Conn) error
	ServerNames() []string
}

type ServeBackHandler struct {
	server RelayedServer
	now    func() time.Time

	recycle atomic.Int64
}

func NewServeBackHandler(server RelayedServer) *ServeBackHandler {
	handler := &ServeBackHandler{server: server, now: time.Now}
	handler.recycle.Store(int64(serveBackRecycle))
	return handler
}

func (*ServeBackHandler) Kind() domain.Kind { return domain.KindRunServeBack }

func (h *ServeBackHandler) Validate(spec domain.Spec) error {
	_, err := h.decode(spec)
	return err
}

func (h *ServeBackHandler) decode(spec domain.Spec) (runseat.ServeBack, error) {
	var back runseat.ServeBack
	if err := json.Unmarshal(spec.Payload, &back); err != nil {
		return back, fmt.Errorf("decode serve back-link: %w", err)
	}
	if err := back.Validate(h.now()); err != nil {
		return back, err
	}
	if h.server == nil {
		return back, errors.New("this Worker has no relayed listener")
	}
	return back, nil
}

func (h *ServeBackHandler) Execute(ctx context.Context, spec domain.Spec) (domain.Result, error) {
	back, err := h.decode(spec)
	if err != nil {
		return domain.Result{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, back.ExpiresAt)
	defer cancel()

	digest := sha256.Sum256([]byte(back.Token))
	detach := h.server.Attach(runseat.ServeRelayMountPath, back.RelayID, func(response http.ResponseWriter, request *http.Request, parts []string) {
		if len(parts) != 1 || parts[0] != runseat.ServeRelayProof || request.Method != http.MethodGet || request.TLS == nil {
			http.NotFound(response, request)
			return
		}
		exported, err := request.TLS.ExportKeyingMaterial(runseat.ServeRelayProofLabel, nil, 32)
		if err != nil {
			http.Error(response, "no exporter", http.StatusBadRequest)
			return
		}
		_, _ = response.Write([]byte(runseat.ServeRelayProofValue(hex.EncodeToString(digest[:]), exported)))
	})
	defer detach()
	log.Printf("serve back-link to relay %s at %s: started", back.RelayID, back.BaseURL)
	var names atomic.Value
	names.Store(strings.Join(h.sortedNames(), ","))

	var lastHeld atomic.Int64
	var baseOnce sync.Once
	var release func()
	held := func() {
		baseOnce.Do(func() { release = h.server.SetRelayBase(back.BaseURL) })
		lastHeld.Store(h.now().UnixNano())
	}
	done := make(chan struct{}, serveBackIdle)
	for range serveBackIdle {
		go func() {
			defer func() { done <- struct{}{} }()
			h.keep(ctx, back, &names, held)
		}()
	}

	ticker := time.NewTicker(serveBackNamesCheck)
	defer ticker.Stop()
	reported := ""
	for {
		select {
		case <-ctx.Done():
			for range serveBackIdle {
				<-done
			}
			if release != nil {
				release()
			}
			return domain.Result{}, nil
		case <-ticker.C:
			names.Store(strings.Join(h.sortedNames(), ","))
			state := "false"
			if last := lastHeld.Load(); last != 0 && h.now().Sub(time.Unix(0, last)) < serveBackDown {
				state = "true"
			}
			if state != reported {
				reported = state
				log.Printf("serve back-link to relay %s: up %s", back.RelayID, state)
				workloadprogress.Report(ctx, map[string]string{runseat.ServeBackProgressUp: state})
			}
		}
	}
}

func (h *ServeBackHandler) sortedNames() []string {
	names := h.server.ServerNames()
	slices.Sort(names)
	return names
}

func (h *ServeBackHandler) keep(ctx context.Context, back runseat.ServeBack, names *atomic.Value, held func()) {
	wait := time.Second
	for ctx.Err() == nil {
		announced := names.Load().(string)
		conn, err := roomworkloads.DialUpgrade(ctx, back.BaseURL, runseat.ServeRelayMountPath+"/"+back.RelayID, back.CertSHA,
			runseat.ServeRelayUpgrade, back.Token, map[string]string{runseat.ServeRelayNamesHeader: announced})
		if err != nil {
			if !lanes.SleepContext(ctx, wait) {
				return
			}
			wait = min(2*wait, 30*time.Second)
			continue
		}
		wait = time.Second
		held()
		reader := bufio.NewReader(conn)
		arrived := make(chan error, 1)
		go func() {
			_, err := reader.Peek(1)
			arrived <- err
		}()
		recycle := time.NewTimer(time.Duration(h.recycle.Load()))
		changed := time.NewTicker(serveBackNamesCheck)
		fed := false
	idle:
		for {
			select {
			case <-changed.C:

				held()
				if names.Load().(string) != announced {
					break idle
				}
			case err := <-arrived:
				if err == nil {
					fed = h.server.Feed(&peekedConn{Conn: conn, reader: reader}) == nil
				}
				break idle
			case <-ctx.Done():
				break idle
			case <-recycle.C:
				break idle
			}
		}
		recycle.Stop()
		changed.Stop()
		if !fed {
			_ = conn.Close()
		}
	}
}

type peekedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
