package host

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func TestStrongSandboxCommandsApplyIsolationAndResourceLimits(t *testing.T) {
	runner := newStrongSandboxRunner("/bin/echo", "/bin/echo", 0, nil).(*strongSandboxRunner)
	execution := SandboxExecution{
		Sandbox: contracts.ActionSandbox{Runtime: SandboxOCI,
			OCIImage: "registry.example/action@sha256:" + strings.Repeat("a", 64), Command: []string{"run-action"}},
		Entrypoint: filepath.Join(t.TempDir(), "artifact"), Workspace: t.TempDir(), MemoryLimitMB: 128, CPUMillis: 500,
	}
	command, _, err := runner.ociCommand(context.Background(), execution)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(command.Args, " ")
	for _, required := range []string{"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=64", "--pull=never", "--memory=134217728", "--cpus=0.500"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("OCI command misses %s: %s", required, joined)
		}
	}
	execution.Sandbox = contracts.ActionSandbox{Runtime: SandboxWASI, Fuel: 1234}
	wasi, err := runner.wasiCommand(context.Background(), execution)
	if err != nil {
		t.Fatal(err)
	}
	wasiArgs := strings.Join(wasi.Args, " ")
	for _, required := range []string{"fuel=1234", "max-memory-size=134217728", "max-instances=1", "::/workspace"} {
		if !strings.Contains(wasiArgs, required) {
			t.Fatalf("WASI command misses %s: %s", required, wasiArgs)
		}
	}
	execution.Sandbox = contracts.ActionSandbox{Runtime: SandboxOCI, OCIImage: "registry.example/action:latest"}
	if _, _, err := runner.ociCommand(context.Background(), execution); err == nil {
		t.Fatal("mutable OCI image tag was accepted")
	}
}

func TestSandboxResultRejectsSymlink(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target.json")
	if err := os.WriteFile(target, []byte(`{"ok":true,"result":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "result.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readSandboxResult(link, 1024); err == nil {
		t.Fatal("symlink result was accepted")
	}
}

func TestHostRPCRejectsUngrantedMethodsAndArtifactTraversal(t *testing.T) {
	host, err := NewHostRPC(domain.Spec{WorkloadID: "work", Security: domain.SecurityPolicy{Permissions: []string{"storage:write"}}},
		contracts.ActionExecution{TaskID: "task", HostRPCMethods: []string{"state.get"}}, t.TempDir(), HostRPCConfig{})
	if err != nil {
		t.Fatal(err)
	}
	response := host.Call(context.Background(), RPCRequest{ID: "1", Method: "secrets.get", Args: json.RawMessage(`{"name":"x"}`)})
	if response.OK || !strings.Contains(response.Error, "not granted") {
		t.Fatalf("unexpected response: %+v", response)
	}
}

func TestActionCacheRequiresTrustedPublisherAndRejectsArchiveTraversal(t *testing.T) {
	if _, err := NewHandler(Config{CacheRoot: t.TempDir(), ScratchRoot: t.TempDir(), RequirePublisherSignature: true}, true); err == nil {
		t.Fatal("signature policy accepted an empty publisher trust store")
	}

	var archive bytes.Buffer
	w := tar.NewWriter(&archive)
	contents := []byte("escape")
	if err := w.WriteHeader(&tar.Header{Name: "../escape.wasm", Mode: 0o500, Size: int64(len(contents)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(contents); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archive.Bytes())
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write(archive.Bytes())
	}))
	defer server.Close()
	serverHost := strings.Split(strings.TrimPrefix(server.URL, "http://"), ":")[0]
	cache, err := NewArtifactCache(t.TempDir(), nil, int64(archive.Len()+1), false, []string{serverHost}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cache.Ensure(context.Background(), contracts.ActionExecution{
		Entrypoint: "action.wasm", ArtifactSHA256: hex.EncodeToString(digest[:]),
		RegistryArtifact: &contracts.ActionRegistryArtifact{
			URL: server.URL, MediaType: "application/x-tar", SizeBytes: int64(archive.Len()),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("archive traversal was not rejected: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(cache.root), "escape.wasm")); !os.IsNotExist(err) {
		t.Fatalf("archive traversal created a file outside the cache: %v", err)
	}
}

func TestCapabilityRedirectIsRejectedBeforeFollowing(t *testing.T) {
	var redirected atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Store(true)
	}))
	defer destination.Close()
	destinationURL := strings.Replace(destination.URL, "127.0.0.1", "localhost", 1)
	source := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Location", destinationURL)
		response.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	client := RestrictedHTTPClient(nil, []string{"127.0.0.1"})
	request, err := http.NewRequest(http.MethodGet, source.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(request); err == nil {
		t.Fatal("redirect to a non-allowlisted host was accepted")
	}
	if redirected.Load() {
		t.Fatal("redirect destination was contacted before policy validation")
	}
}

func TestHostRPCRejectsMismatchedRequestFilename(t *testing.T) {
	host, err := NewHostRPC(domain.Spec{WorkloadID: "work"},
		contracts.ActionExecution{TaskID: "task", HostRPCMethods: []string{"state.get"}}, t.TempDir(), HostRPCConfig{})
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	request := RPCRequest{ID: "../../escape", Method: "state.get"}
	encoded, _ := json.Marshal(request)
	if err := os.WriteFile(filepath.Join(directory, "safe.request.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := host.handleRequestFile(context.Background(), directory, "safe.request.json"); err != nil {
		t.Fatal(err)
	}

	answer, err := os.ReadFile(filepath.Join(directory, "safe.response.json"))
	if err != nil || !strings.Contains(string(answer), `"ok":false`) {
		t.Fatalf("mismatched RPC request id was not refused: %s %v", answer, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(directory), "escape.response.json")); !os.IsNotExist(err) {
		t.Fatalf("RPC request escaped its mailbox: %v", err)
	}
}
