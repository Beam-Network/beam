package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Beam-Network/beam/internal/planes"
	"github.com/Beam-Network/beam/internal/worker/planeapi"
)

const (
	DefaultReadyTimeout = 2 * time.Minute

	DefaultSilenceTimeout = 10 * time.Second

	stopDelay = 10 * time.Second
)

type Process struct {
	Name string

	Executable string

	Arguments []string

	SocketDir string

	Environment []string

	EnvironmentPrefixes []string

	ExtraEnvironment []string

	Config func() (any, error)

	Hooks planeapi.SessionHooks

	Attach   func(*planeapi.Session)
	Detach   func(*planeapi.Session)
	Withdraw func()

	Restore func()

	SilenceTimeout time.Duration

	ReadyTimeout time.Duration

	Stdout, Stderr io.Writer

	Place func(pid int) error

	CgroupDir string

	Idle func() <-chan struct{}

	pid atomic.Int64

	cgroupFallback sync.Once
}

func (p *Process) Run(ctx context.Context, handle *planes.Handle) error {
	var config any = struct{}{}
	if p.Config != nil {
		value, err := p.Config()
		if err != nil {
			return fmt.Errorf("%s plane configuration: %w", p.Name, err)
		}
		config = value
	}
	listener, err := planeapi.Listen(p.SocketDir, p.Name)
	if err != nil {
		return fmt.Errorf("%s plane socket: %w", p.Name, err)
	}
	defer listener.Close()
	stderr := p.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	tail, stderrWriter, err := startStderrTail(stderr)
	if err != nil {
		return fmt.Errorf("%s plane output: %w", p.Name, err)
	}
	command, born, err := p.start(ctx, listener, stderrWriter)
	_ = stderrWriter.Close()
	if err != nil {
		return err
	}
	p.started(command.Process.Pid, born)
	defer p.pid.Store(0)
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()

	defer killGroup(command.Process.Pid)

	stop := func() error {
		if command.Process != nil {
			_ = command.Process.Signal(syscall.SIGTERM)
		}
		select {
		case err := <-exited:
			return err
		case <-time.After(stopDelay):
			_ = command.Process.Kill()
			return <-exited
		}
	}
	readyTimeout := p.ReadyTimeout
	if readyTimeout <= 0 {
		readyTimeout = DefaultReadyTimeout
	}
	startContext, cancelStart := context.WithTimeout(ctx, readyTimeout)
	defer cancelStart()

	session, err := p.connect(startContext, listener, exited)
	if err != nil {
		if exitErr, ok := exitedError(err); ok {
			return fmt.Errorf("%s plane exited before it connected: %v", p.Name, exitErr)
		}
		_ = stop()
		return err
	}
	_ = listener.Close()
	go session.Run()
	defer session.Close()
	if err := session.Configure(config); err != nil {
		_ = stop()
		return fmt.Errorf("configure the %s plane: %w", p.Name, err)
	}
	select {
	case <-session.Ready():
	case <-session.Done():
		exitErr := stop()
		return fmt.Errorf("%s plane did not start: %v (%s)", p.Name, session.Err(), describeExit(exitErr))
	case err := <-exited:
		_ = session.Close()
		<-session.Done()
		return fmt.Errorf("%s plane did not start: %v (%s)", p.Name, session.Err(), describeExit(err))
	case <-startContext.Done():
		exitErr := stop()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s plane not ready after %s (%s)", p.Name, readyTimeout, describeExit(exitErr))
	}
	if p.Attach != nil {
		p.Attach(session)
	}
	lost := sync.OnceFunc(func() {
		if p.Detach != nil {
			p.Detach(session)
		}
		if p.Withdraw != nil {
			p.Withdraw()
		}
	})
	defer lost()

	conclude := func() { session.Conclude(planeapi.CrashedExecution(tail.settled())) }
	defer session.Conclude("")
	if p.Restore != nil {
		p.Restore()
	}
	handle.Ready()
	silence := p.SilenceTimeout
	if silence <= 0 {
		silence = DefaultSilenceTimeout
	}
	watch := time.NewTicker(min(silence/4, time.Second))
	defer watch.Stop()

	draining := handle.Draining()
	var idle <-chan struct{}
	for {
		select {
		case err := <-exited:
			lost()
			conclude()
			return fmt.Errorf("%s plane exited: %s", p.Name, describeExit(err))
		case <-session.Done():
			lost()
			err := stop()
			conclude()
			return fmt.Errorf("%s plane connection closed: %v (%s)", p.Name, session.Err(), describeExit(err))
		case <-watch.C:
			if quiet := time.Since(session.LastFrame()); quiet > silence {

				lost()
				_ = session.Close()
				_ = command.Process.Kill()
				err := <-exited
				return fmt.Errorf("%s plane silent for %s, killed (%s)", p.Name, quiet.Round(time.Second), describeExit(err))
			}
			continue
		case <-ctx.Done():
			_ = stop()
			return ctx.Err()
		case <-draining:
			draining, idle = nil, closedChannel
			if p.Idle != nil {
				idle = p.Idle()
			}
		case <-idle:
			if err := session.Drain(); err != nil {
				_ = stop()
				return nil
			}
			select {
			case <-exited:
			case <-ctx.Done():
				_ = stop()
			}
			return nil
		}
	}
}

func (p *Process) connect(ctx context.Context, listener *planeapi.Listener, exited <-chan error) (*planeapi.Session, error) {
	type accepted struct {
		conn *planeapi.Conn
		err  error
	}
	acceptContext, cancel := context.WithCancel(ctx)
	defer cancel()
	result := make(chan accepted, 1)
	go func() {
		conn, _, err := listener.Accept(acceptContext)
		result <- accepted{conn: conn, err: err}
	}()
	select {
	case got := <-result:
		if got.err != nil {
			return nil, fmt.Errorf("%s plane did not connect: %w", p.Name, got.err)
		}
		return planeapi.NewSession(got.conn, p.Name, p.Hooks), nil
	case err := <-exited:
		cancel()
		if got := <-result; got.conn != nil {
			_ = got.conn.Close()
		}
		return nil, &exitError{err: err}
	}
}

type exitError struct{ err error }

func (e *exitError) Error() string { return describeExit(e.err) }

func exitedError(err error) (string, bool) {
	var exit *exitError
	if errors.As(err, &exit) {
		return describeExit(exit.err), true
	}
	return "", false
}

func describeExit(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

func (p *Process) command(ctx context.Context, listener *planeapi.Listener, stderr *os.File) (*exec.Cmd, error) {
	executable := p.Executable
	if executable == "" {
		resolved, err := os.Executable()
		if err != nil {
			return nil, err
		}
		executable = resolved
	}
	arguments := p.Arguments
	if arguments == nil {
		arguments = []string{"plane", p.Name}
	}
	command := exec.CommandContext(ctx, executable, arguments...)
	environment := p.Environment
	if environment == nil {
		environment = PlaneEnvironment(p.EnvironmentPrefixes...)
	}
	command.Env = append(append(withTracebackLabels(environment), p.ExtraEnvironment...), listener.Environment()...)
	command.Stdout, command.Stderr = p.Stdout, stderr
	if command.Stdout == nil {
		command.Stdout = os.Stdout
	}
	command.Cancel = func() error {
		if command.Process == nil {
			return os.ErrProcessDone
		}
		return command.Process.Signal(syscall.SIGTERM)
	}
	command.WaitDelay = stopDelay

	ownProcessGroup(command)
	dieWithParent(command)
	return command, nil
}

func withTracebackLabels(environment []string) []string {
	environment = slices.Clone(environment)
	for index, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "GODEBUG="); ok {
			if value != "" {
				value += ","
			}
			environment[index] = "GODEBUG=" + value + "tracebacklabels=1"
			return environment
		}
	}
	return append(environment, "GODEBUG=tracebacklabels=1")
}

var planeEnvironment = struct{ names, prefixes []string }{
	names: []string{"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TMP", "TEMP", "TZ", "LANG", "LANGUAGE",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "LD_LIBRARY_PATH", "XDG_RUNTIME_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
		"DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "DOCKER_CONTEXT", "CONTAINER_HOST",
		"XDG_CONFIG_HOME",
		"NVIDIA_VISIBLE_DEVICES", "NVIDIA_DRIVER_CAPABILITIES", "CUDA_VISIBLE_DEVICES",
		"GODEBUG", "GOMAXPROCS", "GOMEMLIMIT", "GOGC", "GOTRACEBACK"},
	prefixes: []string{"LC_", "CONTAINERS_"},
}

func PlaneEnvironment(prefixes ...string) []string {
	var environment []string
	prefixes = append(slices.Clone(planeEnvironment.prefixes),
		slices.DeleteFunc(slices.Clone(prefixes), func(prefix string) bool { return !safeEnvironmentPrefix(prefix) })...)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		allowed := slices.Contains(planeEnvironment.names, name)
		for _, prefix := range prefixes {
			allowed = allowed || strings.HasPrefix(name, prefix)
		}
		if allowed {
			environment = append(environment, entry)
		}
	}
	return environment
}
