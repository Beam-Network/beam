//go:build unix

package seat

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func (f *serveTestSeat) serveOperation(t *testing.T, s *seatServe, operation string, payload map[string]any) string {
	t.Helper()
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", s.socket)
	}}}
	body, _ := json.Marshal(payload)
	request, _ := http.NewRequest(http.MethodPost, "http://seat/ops/"+operation, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+f.ticket)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return string(answer)
}

type checkingMounts struct {
	recordingMounts
	check func()
}

func (m *checkingMounts) MountServe(ctx context.Context, mount runseat.ServeMount) (runseat.ServeMountReply, error) {
	m.check()
	return m.recordingMounts.MountServe(ctx, mount)
}

func engineLog(t *testing.T, engine string) (string, func() []string) {
	t.Helper()
	directory := t.TempDir()
	log := filepath.Join(directory, "engine.log")
	script := filepath.Join(directory, "engine")
	body := `#!/bin/sh
echo "$*" >> "` + log + `"
case "$1" in ps) echo leftover-serve-container; exit 0 ;; esac
exec "` + engine + `" "$@"
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script, func() []string {
		data, _ := os.ReadFile(log)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func (f *serveTestSeat) resumed(t *testing.T, engine string, mounts serveMounterCount) (*seatHost, *seatServe) {
	t.Helper()
	config := f.host.actions.Config
	config.OCIBinary = engine
	host := &seatHost{actions: &computehost.Handler{Config: config}, spec: f.host.spec, seat: f.host.seat,
		directory: f.host.directory, workspace: f.host.workspace, inbox: f.host.inbox, artifacts: f.host.artifacts,
		done: make(chan struct{})}
	if err := host.prepare(); err != nil {
		t.Fatal(err)
	}
	if !host.restored {
		t.Fatal("the seat host found no state of its earlier process")
	}
	s := &seatServe{host: host, serve: f.serve.serve, mounter: mounts}
	t.Cleanup(s.close)
	return host, s
}

type serveMounterCount interface {
	MountServe(context.Context, runseat.ServeMount) (runseat.ServeMountReply, error)
	UnmountServe(context.Context, string, string) error
	count() int
}

func runtimeEvents(host *seatHost) int {
	host.mu.Lock()
	defer host.mu.Unlock()
	count := 0
	for _, event := range host.state.Events {
		if event.Kind == runseat.EventRuntime {
			count++
		}
	}
	return count
}

func TestServeSeatResumedStartsItsServiceAgain(t *testing.T) {
	f := newServeTestSeat(t, nil, false)
	ctx := context.Background()
	if failure := f.serve.start(ctx); failure != nil {
		t.Fatalf("seat start: %v", failure)
	}
	const serviceID = "msvc_resume00001"
	answer := f.serveOperation(t, f.serve, modelserve.OperationStart,
		map[string]any{"serviceId": serviceID, "predict": json.RawMessage(serveTestPredict)})
	if !strings.Contains(answer, `"type":"result"`) {
		t.Fatalf("serve.start answered %s", answer)
	}
	if _, err := os.Stat(filepath.Join(f.host.directory, serveServiceFile)); err != nil {
		t.Fatalf("the client's start is not recorded: %v", err)
	}

	f.serve.kill()
	f.host.releaseModels(false)
	if loads := findLoads(f.host.directory); len(loads) != 0 {
		t.Fatalf("the service outlived its plane: %v", loads)
	}

	engine, commands := engineLog(t, f.host.actions.Config.OCIBinary)
	var mu sync.Mutex
	stateAtMount := ""
	var s *seatServe
	mounts := &checkingMounts{check: func() {
		mu.Lock()
		defer mu.Unlock()
		stateAtMount, _ = serviceState(s.manager.Status(serviceID), serviceID)
	}}
	host, s := f.resumed(t, engine, mounts)
	before := runtimeEvents(host)
	if failure := s.start(ctx); failure != nil {
		t.Fatalf("resumed seat start: %v", failure)
	}
	mu.Lock()
	if stateAtMount != "ready" {
		t.Fatalf("the resumed seat mounted its endpoint with its service %s", stateAtMount)
	}
	mu.Unlock()
	if mounts.count() != 1 || runtimeEvents(host) != before+1 {
		t.Fatalf("the resumed seat's endpoint: %d mounts, %d runtime events after %d", mounts.count(), runtimeEvents(host), before)
	}
	if state, detail := serviceState(s.manager.Status(serviceID), serviceID); state != "ready" {
		t.Fatalf("the resumed seat's service is %s: %s", state, detail)
	}
	if loads := findLoads(host.directory); len(loads) != 1 {
		t.Fatalf("the resumed seat's program loaded %d times", len(loads))
	}
	removed, runs := -1, 0
	for i, command := range commands() {
		if command == "rm --force leftover-serve-container" && removed < 0 {
			removed = i
		}
		if strings.HasPrefix(command, "run ") {
			runs++
			if removed < 0 {
				t.Fatalf("the service ran before the earlier container was removed: %v", commands())
			}
		}
	}
	if removed < 0 || runs != 1 {
		t.Fatalf("engine commands %v: the leftover container removed at %d, %d runs", commands(), removed, runs)
	}

	answer = f.serveOperation(t, s, modelserve.OperationStop, map[string]any{"serviceId": serviceID})
	if !strings.Contains(answer, `"type":"result"`) {
		t.Fatalf("serve.stop answered %s", answer)
	}
	if _, err := os.Stat(filepath.Join(host.directory, serveServiceFile)); !os.IsNotExist(err) {
		t.Fatalf("a stopped service is still recorded: %v", err)
	}
	s.kill()
	host.releaseModels(false)
	again := &recordingMounts{}
	_, stopped := f.resumed(t, f.host.actions.Config.OCIBinary, again)
	if failure := stopped.start(ctx); failure != nil {
		t.Fatalf("resumed seat start: %v", failure)
	}
	if again.count() != 1 {
		t.Fatalf("the resumed seat mounted %d times", again.count())
	}
	if state, _ := serviceState(stopped.manager.Status(serviceID), serviceID); state != "missing" {
		t.Fatalf("a service its client stopped is %s after a resume", state)
	}
}

func TestServeSeatResumedFailsWithoutItsService(t *testing.T) {
	f := newServeTestSeat(t, nil, false)
	ctx := context.Background()
	if failure := f.serve.start(ctx); failure != nil {
		t.Fatalf("seat start: %v", failure)
	}
	f.serve.recordService("msvc_resume00002", json.RawMessage(serveTestPredict))
	f.serve.kill()
	f.host.releaseModels(false)

	broken := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\ncase \"$1\" in run) exit 125 ;; esac\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mounts := &recordingMounts{}
	_, s := f.resumed(t, broken, mounts)
	failure := s.start(ctx)
	if failure == nil || failure.code != "sandbox_failed" || !failure.retryable || !strings.Contains(failure.detail, "msvc_resume00002") {
		t.Fatalf("a resumed seat without its service: %v", failure)
	}
	if mounts.count() != 0 {
		t.Fatalf("a resumed seat without its service mounted its endpoint %d times", mounts.count())
	}

	assertWorkerOwned(t, s.host.modelFolders)
}

func assertWorkerOwned(t *testing.T, folders []string) {
	t.Helper()
	if len(folders) == 0 {
		t.Fatal("the seat prepared no model folder")
	}
	files := 0
	for _, folder := range folders {
		_ = filepath.Walk(folder, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			stat := info.Sys().(*syscall.Stat_t)
			if int(stat.Uid) != os.Geteuid() {
				t.Errorf("%s: owner %d, want the Worker's (%d)", path, stat.Uid, os.Geteuid())
			}
			if info.Mode().IsRegular() {
				files++
				if info.Mode().Perm() != 0o444 {
					t.Errorf("%s: mode %v, want 0444", path, info.Mode().Perm())
				}
			}
			return nil
		})
	}
	if files == 0 {
		t.Fatal("the model folders hold no file")
	}
}

func findLoads(folder string) []string {
	found := []string{}
	_ = filepath.Walk(folder, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Name() == "load.json" {
			found = append(found, path)
		}
		return nil
	})
	return found
}
