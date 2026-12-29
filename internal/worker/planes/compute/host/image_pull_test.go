package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/registryauth"
)

const pullTestDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func fakeRegistryEngine(t *testing.T, wantAuth string) (engine, state string) {
	t.Helper()
	state = t.TempDir()
	engine = filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
state='` + state + `'
case "$1" in
image)
  [ -f "$state/pulled" ] || exit 1
  printf '["ghcr.io/example-org/beam-actions/predict-llamacpp@` + pullTestDigest + `"]\n'
  ;;
pull)
  echo "$@" > "$state/args"
  env > "$state/env"
  if [ -n "$DOCKER_CONFIG" ] && grep -q '"auth":"` + wantAuth + `"' "$DOCKER_CONFIG/config.json" 2>/dev/null; then
    echo "$DOCKER_CONFIG" > "$state/auth-dir"
    touch "$state/pulled"
    echo "Status: Downloaded newer image"
    exit 0
  fi
  echo "Error response from daemon: Head \"https://ghcr.io/v2/beam-network/beam-actions/predict-llamacpp/manifests/` + pullTestDigest + `\": unauthorized" >&2
  exit 1
  ;;
esac
`
	if err := os.WriteFile(engine, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return engine, state
}

const pullTestAuth = "Ym90OnB1bGwtc2VjcmV0"

const pullTestImage = "ghcr.io/example-org/beam-actions/predict-llamacpp@" + pullTestDigest

func assertPulledWithCredentials(t *testing.T, state string) {
	t.Helper()
	args, _ := os.ReadFile(filepath.Join(state, "args"))
	if strings.TrimSpace(string(args)) != "pull "+pullTestImage {
		t.Fatalf("pull args %q", args)
	}
	environment, _ := os.ReadFile(filepath.Join(state, "env"))
	if strings.Contains(string(environment), "pull-secret") || strings.Contains(string(environment), pullTestAuth) {
		t.Fatal("the pull's environment carries the secret itself")
	}
	directory, _ := os.ReadFile(filepath.Join(state, "auth-dir"))
	if _, err := os.Stat(strings.TrimSpace(string(directory))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the pull's auth file outlives it: %q", directory)
	}
}

func TestSandboxPullsPrivateImageWithOperatorCredentials(t *testing.T) {
	engine, state := fakeRegistryEngine(t, pullTestAuth)
	store, err := registryauth.Load("", "ghcr.io=bot:pull-secret")
	if err != nil {
		t.Fatal(err)
	}
	runner := newStrongSandboxRunner(engine, "", 0, store).(*strongSandboxRunner)
	if err := runner.EnsureImage(context.Background(), pullTestImage, true); err != nil {
		t.Fatal(err)
	}
	assertPulledWithCredentials(t, state)
}

func TestSandboxPullWithoutCredentialsFailsClearly(t *testing.T) {
	engine, _ := fakeRegistryEngine(t, pullTestAuth)
	runner := newStrongSandboxRunner(engine, "", 0, nil).(*strongSandboxRunner)
	err := runner.EnsureImage(context.Background(), pullTestImage, true)
	if err == nil || !strings.Contains(err.Error(), "unauthorized") ||
		!strings.Contains(err.Error(), "holds no registry credentials for ghcr.io") {
		t.Fatalf("pull error %v", err)
	}

	store, _ := registryauth.Load("", "ghcr.io=bot:pull-secret")
	runner = newStrongSandboxRunner(engine, "", 0, store).(*strongSandboxRunner)
	if err := runner.EnsureImage(context.Background(), pullTestImage, false); !errors.Is(err, ErrImageNotPulled) {
		t.Fatalf("pull not allowed: %v", err)
	}
}

func TestServeImagePolicyPullsWithOperatorCredentials(t *testing.T) {
	engine, state := fakeRegistryEngine(t, pullTestAuth)
	store, _ := registryauth.Load("", "ghcr.io=bot:pull-secret")
	if err := ServeImagePolicy([]string{"docker.io", "ghcr.io"}, store)(context.Background(), engine, pullTestImage, nil); err != nil {
		t.Fatal(err)
	}
	assertPulledWithCredentials(t, state)
}

func TestServeImagePolicyRefusals(t *testing.T) {
	engine, state := fakeRegistryEngine(t, pullTestAuth)
	store, _ := registryauth.Load("", "ghcr.io=bot:pull-secret")

	err := ServeImagePolicy([]string{"docker.io"}, store)(context.Background(), engine, pullTestImage, nil)
	var serveErr *modelserve.Error
	if !errors.As(err, &serveErr) || !strings.Contains(serveErr.Message, "does not allow pulling from ghcr.io") {
		t.Fatalf("not allowed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(state, "args")); statErr == nil {
		t.Fatal("a registry off the allow-list was pulled")
	}

	err = ServeImagePolicy([]string{"ghcr.io"}, nil)(context.Background(), engine, pullTestImage, nil)
	if !errors.As(err, &serveErr) || serveErr.Code != modelserve.CodeRuntimeUnavailable ||
		!strings.Contains(serveErr.Message, "holds no registry credentials for ghcr.io") {
		t.Fatalf("no credentials: %v", err)
	}

	wrong, _ := registryauth.Load("", "ghcr.io=bot:wrong-secret")
	err = ServeImagePolicy([]string{"ghcr.io"}, wrong)(context.Background(), engine, pullTestImage, nil)
	if !errors.As(err, &serveErr) || !strings.Contains(serveErr.Message, "with this Worker's credentials for ghcr.io") ||
		strings.Contains(serveErr.Message, "wrong-secret") {
		t.Fatalf("refused credentials: %v", err)
	}

	if err := ServeImagePolicy([]string{"ghcr.io"}, store)(context.Background(), engine, "ghcr.io/example-org/x:latest", nil); err == nil {
		t.Fatal("a tag-only image was accepted")
	}
}
