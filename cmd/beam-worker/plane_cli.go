package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Beam-Network/beam/internal/worker/server"
)

var planeCommands = []string{"status", server.PlaneEnable, server.PlaneDisable, server.PlaneDrain}

func planeEntry(arguments []string) {
	if len(arguments) > 0 && contains(planeCommands, arguments[0]) {
		os.Exit(planeCommand(arguments, os.Stdout, os.Stderr))
	}
	servePlane(arguments)
}

func planeCommand(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("plane", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", envOrDefault("BEAM_WORKER_ADDR", "127.0.0.1:8780"), "the Worker's control API address (serve --addr)")
	token := flags.String("control-token", os.Getenv("BEAM_WORKER_CONTROL_TOKEN"), "control API bearer token; read from control-token next to --state when empty")
	statePath := flags.String("state", "data/worker/workloads.json", "the Worker's workload journal (serve --state), next to its control-token")
	asJSON := flags.Bool("json", false, "print the planes as JSON, as the API answers")
	wait := flags.Bool("wait", false, "drain: wait until the plane stopped")
	timeout := flags.Duration("timeout", 0, "drain: how long the plane's workloads may run before it is stopped (serve --plane-drain-timeout when zero)")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: beam-worker plane status [name] | enable <name> | disable <name> | drain <name> [--wait] [--timeout 30m] [options]")
		flags.PrintDefaults()
	}
	command, rest := "", arguments
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		command, rest = rest[0], rest[1:]
	}
	name := ""
	if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		name, rest = rest[0], rest[1:]
	}
	if err := flags.Parse(rest); err != nil {
		return 2
	}
	if flags.NArg() > 0 || !contains(planeCommands, command) || (command != "status" && name == "") {
		flags.Usage()
		return 2
	}
	client, err := newWorkerClient(*addr, *token, *statePath)
	if err != nil {
		fmt.Fprintf(stderr, "plane %s: %v\n", command, err)
		return 1
	}
	var body []byte
	shown := []server.PlaneStatus{}
	pending := false
	if command == "status" {
		var answer server.PlanesReply
		if body, err = client.do(http.MethodGet, "/v1/worker/planes", &answer); err == nil {
			for _, plane := range answer.Planes {
				if name == "" || plane.Name == name {
					shown = append(shown, plane)
				}
			}
			if name != "" && len(shown) == 0 {
				err = fmt.Errorf("no plane is named %s", name)
			}
		}
	} else {
		path := "/v1/worker/planes/" + url.PathEscape(name) + "/" + command
		if command == server.PlaneDrain {
			query := url.Values{}
			if *wait {
				query.Set("wait", "true")
				client.http.Timeout = 0
			}
			if *timeout > 0 {
				query.Set("timeout", timeout.String())
			}
			if len(query) > 0 {
				path += "?" + query.Encode()
			}
		}
		if command == server.PlaneDisable {
			client.http.Timeout = 3 * time.Minute
		}
		var answer server.PlaneReply
		if body, err = client.do(http.MethodPost, path, &answer); err == nil {
			shown, pending = []server.PlaneStatus{answer.Plane}, answer.Pending
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "plane %s: %v\n", command, err)
		return 1
	}
	if *asJSON {
		if command == "status" {
			body, _ = json.Marshal(server.PlanesReply{Planes: shown})
			body = append(body, '\n')
		}
		_, _ = stdout.Write(body)
		return 0
	}
	printWorkerPlanes(stdout, shown)
	if pending {
		fmt.Fprintf(stdout, "%s: draining; it stops once its workloads ended (beam-worker plane status %s)\n", name, name)
	}
	return 0
}

func printWorkerPlanes(out io.Writer, statuses []server.PlaneStatus) {
	table := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(table, "PLANE\tMODE\tSTATE\tPID\tCRASHES\tRESTARTS\tSINCE\tREASON")
	for _, status := range statuses {
		pid, since := "-", "-"
		if status.PID > 0 {
			pid = fmt.Sprint(status.PID)
		}
		if !status.Since.IsZero() {
			since = status.Since.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\n", status.Name, status.Mode, status.State, pid,
			status.Crashes, status.Restarts, since, status.Reason)
	}
	_ = table.Flush()
	for _, status := range statuses {
		fmt.Fprintf(out, "%s: capabilities %s; advertised %s\n", status.Name, listOrNone(status.Capabilities), listOrNone(status.Advertised))
		if status.Cgroup != "" {
			fmt.Fprintf(out, "%s: cgroup %s (memory.max %s, cpu.max %s)\n", status.Name, status.Cgroup,
				limitText(status.MemoryMax, ""), limitText(status.CPUMax, "m"))
		}
		if status.LastError != "" {
			fmt.Fprintf(out, "%s: last error: %s\n", status.Name, status.LastError)
		}
	}
}

func listOrNone(values []string) string {
	if len(values) == 0 {
		return "none"
	}
	return strings.Join(values, ", ")
}

type workerClient struct {
	base  string
	token string
	http  *http.Client
}

func newWorkerClient(addr, token, statePath string) (*workerClient, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return nil, fmt.Errorf("--addr %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	token = strings.TrimSpace(token)
	if token == "" {
		path := filepath.Join(filepath.Dir(statePath), "control-token")
		stored, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("no --control-token and none readable at %s: %w", path, readErr)
		}
		if token = strings.TrimSpace(string(stored)); token == "" {
			return nil, fmt.Errorf("no --control-token and %s is empty", path)
		}
	}
	return &workerClient{base: "http://" + net.JoinHostPort(host, port), token: token, http: &http.Client{Timeout: 30 * time.Second}}, nil
}

func (c *workerClient) do(method, path string, value any) ([]byte, error) {
	request, err := http.NewRequest(method, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &failure) == nil && failure.Error != "" {
			return body, fmt.Errorf("%s (HTTP %d)", failure.Error, response.StatusCode)
		}
		return body, errors.New(response.Status)
	}
	return body, json.Unmarshal(body, value)
}
