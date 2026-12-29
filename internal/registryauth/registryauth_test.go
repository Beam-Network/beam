package registryauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testImage = "ghcr.io/example-org/beam-actions/predict-llamacpp@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func writeFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "registry-auth.json")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFileAndInline(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("hub-user:hub-secret"))
	path := writeFile(t, `{"auths":{"GHCR.IO":{"username":"bot","password":"file-secret"},
		"https://index.docker.io/v1/":{"auth":"`+auth+`"}}}`, 0o600)
	store, err := Load(path, " ghcr.io=inline:inline-secret , quay.io=q:q-secret")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(store.Hosts(), ","); got != "docker.io,ghcr.io,quay.io" {
		t.Fatalf("hosts %q", got)
	}
	if credential, _ := store.Lookup("ghcr.io"); credential.Password != "inline-secret" {
		t.Fatalf("inline must win over the file for ghcr.io: %v", credential)
	}
	if credential, _ := store.Lookup("index.docker.io"); credential.Username != "hub-user" || credential.Password != "hub-secret" {
		t.Fatalf("docker.io from auth: %v", credential)
	}
	if text := fmt.Sprintf("%v %+v %#v %v %+v %#v", store.hosts["ghcr.io"], store.hosts["ghcr.io"], store.hosts["ghcr.io"],
		store, store, store); strings.Contains(text, "secret") {
		t.Fatalf("a credential prints its secret: %s", text)
	}
}

func TestLoadRefusals(t *testing.T) {
	if _, err := Load(writeFile(t, `{"auths":{"ghcr.io":{"username":"u","password":"p"}}}`, 0o644), ""); err == nil ||
		!strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("a group-readable file must be refused: %v", err)
	}
	if _, err := Load(writeFile(t, `{"auths":{"ghcr.io":{"username":"u"}}}`, 0o600), ""); err == nil {
		t.Fatal("an entry without a password must be refused")
	}
	if _, err := Load(writeFile(t, `{"auths":{"ghcr.io":{}}}`, 0o600), ""); err == nil || !strings.Contains(err.Error(), "credential store") {
		t.Fatalf("an empty entry (docker login with a credential store) must be refused clearly: %v", err)
	}
	if _, err := Load(writeFile(t, `{"auths":{"ghcr.io/a":{"username":"u","password":"p"},"ghcr.io/b":{"username":"v","password":"q"}}}`, 0o600), ""); err == nil {
		t.Fatal("two keys of one host must be refused")
	}
	if _, err := Load(writeFile(t, `{"auths": nope-secret}`, 0o600), ""); err == nil || strings.Contains(err.Error(), "nope-secret") {
		t.Fatalf("invalid JSON must be refused without quoting the file: %v", err)
	}
	if _, err := Load("", "ghcr.io=user-without-token-secret"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("a malformed inline entry must be refused without echoing it: %v", err)
	}
	store, err := Load("", "")
	if err != nil || len(store.Hosts()) != 0 {
		t.Fatalf("no configuration: %v %v", store, err)
	}
}

func TestPullCommandWithoutCredentials(t *testing.T) {
	var store *Store
	command, cleanup, err := store.PullCommand(context.Background(), "/usr/bin/docker", testImage, "ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if command.Env != nil {
		t.Fatal("without credentials the pull keeps the Worker's environment")
	}
	if strings.Join(command.Args, " ") != "/usr/bin/docker pull "+testImage {
		t.Fatalf("args %q", command.Args)
	}
}

func TestPullCommandWithCredentials(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")
	t.Setenv("DOCKER_CONFIG", "/operator/docker")
	store, err := Load("", "ghcr.io=bot:pull-secret")
	if err != nil {
		t.Fatal(err)
	}
	command, cleanup, err := store.PullCommand(context.Background(), "docker", testImage, "ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(command.Args, " "), "pull-secret") {
		t.Fatal("the command line carries the secret")
	}
	var directory string
	for _, entry := range command.Env {
		if value, ok := strings.CutPrefix(entry, "DOCKER_CONFIG="); ok {
			if value == "/operator/docker" {
				t.Fatal("the operator's DOCKER_CONFIG is kept beside the pull's")
			}
			directory = value
		}
	}
	if directory == "" || !strings.Contains(strings.Join(command.Env, "\n"), "REGISTRY_AUTH_FILE="+filepath.Join(directory, "config.json")) {
		t.Fatalf("env %q", command.Env)
	}
	info, err := os.Stat(filepath.Join(directory, "config.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("auth file %v %v", info, err)
	}
	if dirInfo, _ := os.Stat(directory); dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("auth directory mode %v", dirInfo.Mode())
	}
	data, _ := os.ReadFile(filepath.Join(directory, "config.json"))
	var config struct {
		Auths map[string]struct{ Auth string } `json:"auths"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if decoded, _ := base64.StdEncoding.DecodeString(config.Auths["ghcr.io"].Auth); string(decoded) != "bot:pull-secret" {
		t.Fatalf("auth file %s", data)
	}
	cleanup()
	if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cleanup leaves the auth file")
	}
	if _, _, err := store.PullCommand(context.Background(), "docker", "ghcr.io/example-org/x:latest", "ghcr.io"); err == nil {
		t.Fatal("a tag-only image must not get credentials")
	}
}

func TestPullCommandKeepsDockerContext(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("DOCKER_CONTEXT", "")
	operator := t.TempDir()
	t.Setenv("DOCKER_CONFIG", operator)
	if err := os.WriteFile(filepath.Join(operator, "config.json"), []byte(`{"currentContext":"orbstack","credsStore":"osxkeychain"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(operator, "contexts"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, _ := Load("", "docker.io=u:p")
	command, cleanup, err := store.PullCommand(context.Background(), "docker", "alpine@sha256:"+strings.Repeat("a", 64), "docker.io")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	directory := strings.TrimPrefix(command.Env[len(command.Env)-2], "DOCKER_CONFIG=")
	data, _ := os.ReadFile(filepath.Join(directory, "config.json"))
	text := string(data)
	if !strings.Contains(text, `"currentContext":"orbstack"`) || strings.Contains(text, "credsStore") ||
		!strings.Contains(text, `"https://index.docker.io/v1/"`) {
		t.Fatalf("auth file %s", text)
	}
	if target, err := os.Readlink(filepath.Join(directory, "contexts")); err != nil || target != filepath.Join(operator, "contexts") {
		t.Fatalf("contexts link %q %v", target, err)
	}

	t.Setenv("DOCKER_CONTEXT", "colima")
	command, cleanup2, err := store.PullCommand(context.Background(), "docker", "alpine@sha256:"+strings.Repeat("a", 64), "docker.io")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	directory = strings.TrimPrefix(command.Env[len(command.Env)-2], "DOCKER_CONFIG=")
	data, _ = os.ReadFile(filepath.Join(directory, "config.json"))
	if strings.Contains(string(data), "currentContext") {
		t.Fatalf("auth file %s", data)
	}
	if _, err := os.Readlink(filepath.Join(directory, "contexts")); err != nil {
		t.Fatalf("contexts link with DOCKER_CONTEXT: %v", err)
	}
}

func TestPullError(t *testing.T) {
	var none *Store
	err := none.PullError(testImage, "ghcr.io", errors.New("exit status 1"), "unauthorized")
	if !strings.Contains(err.Error(), "holds no registry credentials for ghcr.io") || !strings.Contains(err.Error(), Environment) {
		t.Fatalf("no-credentials error %v", err)
	}
	store, _ := Load("", "ghcr.io=bot:pull-secret")
	err = store.PullError(testImage, "ghcr.io", errors.New("exit status 1"), "denied")
	if !strings.Contains(err.Error(), "with this Worker's credentials for ghcr.io") || strings.Contains(err.Error(), "pull-secret") {
		t.Fatalf("credentials error %v", err)
	}
}
