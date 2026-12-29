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

	"github.com/Beam-Network/beam/internal/orchestrator/supervision"
)

func planeCommand(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("plane", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", envOrDefault("BEAM_ORCHESTRATOR_ADDR", "127.0.0.1:8781"), "Orchestrator API address (serve --addr)")
	token := flags.String("control-token", os.Getenv("BEAM_ORCHESTRATOR_CONTROL_TOKEN"), "Orchestrator API bearer token; read from control-token next to --state when empty")
	statePath := flags.String("state", "data/orchestrator/registry.json", "the orchestrator's registry path (serve --state), next to its control-token")
	asJSON := flags.Bool("json", false, "print the planes as JSON, as the API answers")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: beam-orchestrator plane status [name] | enable <name> | disable <name> | drain <name> [options]")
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
	if flags.NArg() > 0 || command == "" || (command != "status" && name == "") {
		flags.Usage()
		return 2
	}
	client, err := newPlaneClient(*addr, *token, *statePath)
	if err != nil {
		fmt.Fprintf(stderr, "plane %s: %v\n", command, err)
		return 1
	}
	var body []byte
	planesShown := []supervision.Status{}
	switch command {
	case "status":
		var answer struct {
			Planes []supervision.Status `json:"planes"`
		}
		if body, err = client.do(http.MethodGet, "/v1/orchestrator/planes", &answer); err == nil {
			for _, plane := range answer.Planes {
				if name == "" || plane.Name == name {
					planesShown = append(planesShown, plane)
				}
			}
			if name != "" && len(planesShown) == 0 {
				err = fmt.Errorf("no plane is named %s", name)
			}
		}
	case supervision.ActionEnable, supervision.ActionDisable, supervision.ActionDrain:
		var answer struct {
			Plane supervision.Status `json:"plane"`
		}
		if body, err = client.do(http.MethodPost, "/v1/orchestrator/planes/"+url.PathEscape(name)+"/"+command, &answer); err == nil {
			planesShown = []supervision.Status{answer.Plane}
		}
	default:
		flags.Usage()
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "plane %s: %v\n", command, err)
		return 1
	}
	if *asJSON {
		if command == "status" {

			body, _ = json.Marshal(map[string]any{"planes": planesShown})
			body = append(body, '\n')
		}
		_, _ = stdout.Write(body)
		return 0
	}
	printPlanes(stdout, planesShown)
	return 0
}

func printPlanes(out io.Writer, statuses []supervision.Status) {
	table := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(table, "PLANE\tSTATE\tADVERTISED\tCRASHES\tRESTARTS\tSINCE\tREASON")
	for _, status := range statuses {
		advertised := "no"
		if status.Advertised {
			advertised = "yes"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n", status.Name, status.State, advertised, status.Crashes, status.Restarts,
			status.Since.UTC().Format(time.RFC3339), status.Reason)
	}
	_ = table.Flush()
	for _, status := range statuses {
		families := make([]string, 0, len(status.Families))
		for _, family := range status.Families {
			families = append(families, string(family))
		}
		fmt.Fprintf(out, "%s: families %s; capabilities %s\n", status.Name, listOrNone(families), listOrNone(status.Capabilities))
		for _, warning := range status.Warnings {
			fmt.Fprintf(out, "%s: warning: %s\n", status.Name, warning)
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

type planeClient struct {
	base  string
	token string
	http  *http.Client
}

func newPlaneClient(addr, token, statePath string) (*planeClient, error) {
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
	return &planeClient{base: "http://" + net.JoinHostPort(host, port), token: token, http: &http.Client{Timeout: 30 * time.Second}}, nil
}

func (c *planeClient) do(method, path string, value any) ([]byte, error) {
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
