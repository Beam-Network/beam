package registryauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	FileEnvironment = "BEAM_ACTION_REGISTRY_AUTH_FILE"

	Environment = "BEAM_ACTION_REGISTRY_AUTH"
)

type Credential struct {
	Username string
	Password string
}

func (c Credential) String() string   { return c.Username + ":<redacted>" }
func (c Credential) GoString() string { return c.String() }

type Store struct {
	hosts map[string]Credential
}

func (s *Store) String() string   { return "registryauth.Store" + fmt.Sprint(s.Hosts()) }
func (s *Store) GoString() string { return s.String() }

func Load(path, inline string) (*Store, error) {
	store := &Store{hosts: map[string]Credential{}}
	if path = strings.TrimSpace(path); path != "" {
		if err := store.loadFile(path); err != nil {
			return nil, err
		}
	}
	for _, entry := range strings.Split(inline, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		host, login, found := strings.Cut(entry, "=")
		username, password, hasPassword := strings.Cut(login, ":")
		host = NormalizeHost(host)
		if !found || !hasPassword || host == "" || username == "" || password == "" {

			return nil, fmt.Errorf("%s: an entry is not host=user:token", Environment)
		}
		store.hosts[host] = Credential{Username: username, Password: password}
	}
	return store, nil
}

func LoadFromEnvironment(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		path = os.Getenv(FileEnvironment)
	}
	return Load(path, os.Getenv(Environment))
}

type fileFormat struct {
	Auths map[string]struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	} `json:"auths"`
}

func (s *Store) loadFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("registry credentials file: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("registry credentials file %s must be readable by its owner only (chmod 600)", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("registry credentials file: %w", err)
	}
	var file fileFormat
	if err := json.Unmarshal(data, &file); err != nil {

		return fmt.Errorf("registry credentials file %s is not valid JSON", path)
	}
	seen := map[string]string{}
	for key, entry := range file.Auths {
		host := NormalizeHost(key)
		if previous, ok := seen[host]; ok {
			return fmt.Errorf("registry credentials file %s: %q and %q are both %s; keep one", path, previous, key, host)
		}
		seen[host] = key
		if entry.Username == "" && entry.Password == "" && entry.Auth == "" {
			return fmt.Errorf("registry credentials file %s: entry %q holds no login (a credential store's entry from docker login is not enough: write the username and token in the file)", path, key)
		}
		credential := Credential{Username: entry.Username, Password: entry.Password}
		if entry.Auth != "" {
			decoded, decodeErr := base64.StdEncoding.DecodeString(entry.Auth)
			if decodeErr != nil {
				return fmt.Errorf("registry credentials file %s: auth of %s is not base64", path, host)
			}
			credential.Username, credential.Password, _ = strings.Cut(string(decoded), ":")
		}
		if host == "" || credential.Username == "" || credential.Password == "" {
			return fmt.Errorf("registry credentials file %s: entry %q needs a username and a password (or auth)", path, host)
		}
		s.hosts[host] = credential
	}
	return nil
}

func NormalizeHost(key string) string {
	host := strings.ToLower(strings.TrimSpace(key))
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host, _, _ = strings.Cut(host, "/")
	switch host {
	case "index.docker.io", "registry-1.docker.io":
		return "docker.io"
	}
	return host
}

func (s *Store) Hosts() []string {
	if s == nil {
		return nil
	}
	hosts := make([]string, 0, len(s.hosts))
	for host := range s.hosts {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	return hosts
}

func (s *Store) Lookup(host string) (Credential, bool) {
	if s == nil {
		return Credential{}, false
	}
	credential, ok := s.hosts[NormalizeHost(host)]
	return credential, ok
}

func (s *Store) PullCommand(ctx context.Context, engine, image, registry string) (*exec.Cmd, func(), error) {
	if !strings.Contains(image, "@sha256:") {
		return nil, func() {}, errors.New("registry credentials are used for digest-pinned images only")
	}
	command := exec.CommandContext(ctx, engine, "pull", image)
	credential, ok := s.Lookup(registry)
	if !ok {
		return command, func() {}, nil
	}
	removeStaleAuthDirectories()
	directory, err := os.MkdirTemp("", authDirectoryPrefix)
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() { _ = os.RemoveAll(directory) }
	if err := writeAuthFile(directory, NormalizeHost(registry), credential); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	environment := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "DOCKER_CONFIG=") || strings.HasPrefix(entry, "REGISTRY_AUTH_FILE=")
	})
	if os.Getenv("DOCKER_TLS_VERIFY") != "" && os.Getenv("DOCKER_CERT_PATH") == "" {

		if operator := operatorDockerConfig(); operator != "" {
			environment = append(environment, "DOCKER_CERT_PATH="+operator)
		}
	}
	command.Env = append(environment, "DOCKER_CONFIG="+directory,
		"REGISTRY_AUTH_FILE="+filepath.Join(directory, "config.json"))
	return command, cleanup, nil
}

const authDirectoryPrefix = "beam-registry-auth-"

func removeStaleAuthDirectories() {
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), authDirectoryPrefix+"*"))
	for _, match := range matches {
		if info, err := os.Lstat(match); err == nil && info.IsDir() && time.Since(info.ModTime()) > time.Hour {
			_ = os.RemoveAll(match)
		}
	}
}

func operatorDockerConfig() string {
	if directory := os.Getenv("DOCKER_CONFIG"); directory != "" {
		return directory
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		current, userErr := user.Current()
		if userErr != nil || current.HomeDir == "" {
			return ""
		}
		home = current.HomeDir
	}
	return filepath.Join(home, ".docker")
}

func writeAuthFile(directory, host string, credential Credential) error {
	auth := map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(credential.Username + ":" + credential.Password))}
	auths := map[string]any{host: auth}
	if host == "docker.io" {

		auths["https://index.docker.io/v1/"] = auth
	}
	config := map[string]any{"auths": auths}
	if operator := operatorDockerConfig(); operator != "" {

		if info, err := os.Stat(filepath.Join(operator, "contexts")); err == nil && info.IsDir() {
			_ = os.Symlink(filepath.Join(operator, "contexts"), filepath.Join(directory, "contexts"))
		}
		if context := currentDockerContext(operator); context != "" {
			config["currentContext"] = context
		}
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(directory, "config.json"), data, 0o600)
}

func currentDockerContext(directory string) string {
	if os.Getenv("DOCKER_HOST") != "" || os.Getenv("DOCKER_CONTEXT") != "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(directory, "config.json"))
	if err != nil {
		return ""
	}
	var config struct {
		CurrentContext string `json:"currentContext"`
	}
	if json.Unmarshal(data, &config) != nil || config.CurrentContext == "default" {
		return ""
	}
	return config.CurrentContext
}

func (s *Store) PullError(image, registry string, err error, output string) error {
	if _, ok := s.Lookup(registry); ok {
		return fmt.Errorf("pull image %s: %w: %s (the registry refused or failed with this Worker's credentials for %s)",
			image, err, output, NormalizeHost(registry))
	}
	return fmt.Errorf("pull image %s: %w: %s (this Worker holds no registry credentials for %s; a private image needs its operator to set them with --action-registry-auth-file or %s)",
		image, err, output, NormalizeHost(registry), Environment)
}
