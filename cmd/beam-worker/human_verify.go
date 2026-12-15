package main

import (
	"bytes"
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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/worker/server"
)

type humanVerifyReply struct {
	RequestID string `json:"request_id"`
	Kind      string `json:"kind"`
	VerifyURL string `json:"verify_url"`
	ExpiresAt string `json:"expires_at"`
	Push      string `json:"push"`
}

var presenceCodePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func humanVerifyCommand(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("human-verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	apiURL := flags.String("beamcore-public-api-url", os.Getenv("BEAM_PUBLIC_API_URL"), "BeamCore Public API URL the worker registered with")
	apiKey := flags.String("api-key", os.Getenv("BEAM_WORKER_API_KEY"), "the worker's BeamCore API key, the api_key /workers/register returned")
	addr := flags.String("addr", envOrDefault("BEAM_WORKER_ADDR", "127.0.0.1:8780"), "the running Worker's control API address (serve --addr)")
	token := flags.String("control-token", os.Getenv("BEAM_WORKER_CONTROL_TOKEN"), "control API bearer token; read from control-token next to --state when empty")
	statePath := flags.String("state", "data/worker/workloads.json", "the Worker's workload journal (serve --state), next to its control-token")
	newPerson := flags.Bool("new-person", false, "enroll a new person instead of re-verifying the person bound to this worker")
	asJSON := flags.Bool("json", false, "print BeamCore's response with the code as JSON")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: beam-worker human-verify [--new-person] [--json] [--beamcore-public-api-url URL] [--api-key KEY] [--addr ADDR] [--control-token TOKEN] [--state PATH]")
		fmt.Fprintln(stderr, "Reads the BeamCore Public API URL from BEAM_PUBLIC_API_URL and the worker API key (the api_key /workers/register returned) from BEAM_WORKER_API_KEY.")
		fmt.Fprintln(stderr, "Takes the presence code from the running Worker's control API on BEAM_WORKER_ADDR with BEAM_WORKER_CONTROL_TOKEN, or the control-token next to its journal.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		flags.Usage()
		return 2
	}
	base, err := url.Parse(strings.TrimSpace(*apiURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		fmt.Fprintln(stderr, "human-verify: set BEAM_PUBLIC_API_URL (or --beamcore-public-api-url) to the BeamCore Public API URL the worker registered with.")
		return 2
	}
	key := strings.TrimSpace(*apiKey)
	if key == "" {
		fmt.Fprintln(stderr, "human-verify: set BEAM_WORKER_API_KEY (or --api-key) to the api_key /workers/register returned for this worker.")
		return 2
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(*addr))
	if err != nil {
		fmt.Fprintln(stderr, "human-verify: set BEAM_WORKER_ADDR (or --addr) to the running worker's control API address, host:port.")
		return 2
	}

	code, err := presenceCode(host, port, *token, *statePath)
	if err != nil {
		fmt.Fprintln(stderr, "human-verify: "+err.Error()+".")
		return 1
	}
	fields := map[string]string{"code_hash": server.HumanVerificationCodeHash(code)}
	if *newPerson {
		fields["kind"] = "enroll"
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		fmt.Fprintf(stderr, "human-verify: %v\n", err)
		return 1
	}
	endpoint := strings.TrimRight(base.String(), "/") + "/workers/human-verification"
	request, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintf(stderr, "human-verify: %v\n", err)
		return 1
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("x-api-key", key)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		fmt.Fprintf(stderr, "human-verify: could not reach BeamCore at %s: %v\n", base.Redacted(), err)
		return 1
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		fmt.Fprintf(stderr, "human-verify: could not read BeamCore's answer: %v\n", err)
		return 1
	}
	if response.StatusCode != http.StatusCreated {
		fmt.Fprintln(stderr, "human-verify: "+humanVerifyFailure(response, body))
		return 1
	}

	var reply humanVerifyReply
	if err := json.Unmarshal(body, &reply); err != nil {
		fmt.Fprintf(stderr, "human-verify: BeamCore answered with a response that is not JSON: %v\n", err)
		return 1
	}
	link, linkErr := url.ParseRequestURI(reply.VerifyURL)
	expiresAt, expiryErr := time.Parse(time.RFC3339, reply.ExpiresAt)
	if linkErr != nil || (link.Scheme != "http" && link.Scheme != "https") || expiryErr != nil {
		fmt.Fprintln(stderr, "human-verify: BeamCore answered without a valid verify_url and expires_at.")
		return 1
	}
	if *asJSON {
		var answer map[string]json.RawMessage
		if err := json.Unmarshal(body, &answer); err != nil || answer == nil {
			fmt.Fprintln(stderr, "human-verify: BeamCore answered with a response that is not a JSON object.")
			return 1
		}
		answer["code"], _ = json.Marshal(code)
		encoded, _ := json.Marshal(answer)
		_, _ = stdout.Write(encoded)
		fmt.Fprintln(stdout)
		return 0
	}

	fmt.Fprintln(stdout, "Human verification link for this worker:")
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "  Link:    "+reply.VerifyURL)
	fmt.Fprintln(stdout, "  Code:    "+code[:16]+" "+code[16:])
	fmt.Fprintln(stdout, "  Expires: "+expiryText(expiresAt, time.Now()))
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Enter the code on the verify page from this worker's network.")
	if reply.Kind == "reverify" {
		fmt.Fprintln(stdout, "Send this link and the code to the person bound to this worker. They open it, scan the QR code with the YanezYID app and complete a face scan.")
		if reply.Push == "sent" {
			fmt.Fprintln(stdout, "A notification was sent to the bound person's phone.")
		}
	} else {
		fmt.Fprintln(stdout, "Send this link and the code to the person who operates this worker. They open it, scan the QR code with the YanezYID app and complete a face scan.")
	}
	return 0
}

func presenceCode(host, port, token, statePath string) (string, error) {
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	address := net.JoinHostPort(host, port)
	token = strings.TrimSpace(token)
	if token == "" {
		stored, _ := os.ReadFile(filepath.Join(filepath.Dir(statePath), "control-token"))
		token = strings.TrimSpace(string(stored))
	}
	if token == "" {
		return "", errors.New("found no control token for the running worker: set BEAM_WORKER_CONTROL_TOKEN (or --control-token), or --state to the worker's journal next to its control-token file")
	}
	request, err := http.NewRequest(http.MethodPost, "http://"+address+"/v1/human-verification/code", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return "", fmt.Errorf("could not reach the running worker's control API at %s: start the worker, or set BEAM_WORKER_ADDR (or --addr) to its control API address", address)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if err != nil {
		return "", fmt.Errorf("could not read the running worker's answer: %v", err)
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return "", errors.New("the running worker rejected the control token: set BEAM_WORKER_CONTROL_TOKEN (or --control-token) to its token")
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed:
		return "", errors.New("the running worker issues no human verification codes: restart it with this beam-worker version")
	case response.StatusCode != http.StatusOK:
		return "", fmt.Errorf("the running worker answered %s to the code request", response.Status)
	}
	var answer server.HumanVerificationCode
	if json.Unmarshal(body, &answer) != nil || !presenceCodePattern.MatchString(answer.Code) ||
		answer.CodeHash != server.HumanVerificationCodeHash(answer.Code) {
		return "", errors.New("the running worker answered without a valid code")
	}
	return answer.Code, nil
}

func humanVerifyFailure(response *http.Response, body []byte) string {
	var failure struct {
		Error             string `json:"error"`
		RetryAfterSeconds int    `json:"retry_after_seconds"`
	}
	_ = json.Unmarshal(body, &failure)
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return "BeamCore rejected the API key: set BEAM_WORKER_API_KEY to the api_key /workers/register returned for this worker."
	case response.StatusCode == http.StatusForbidden && failure.Error == "worker_key_required":
		return "This API key is not a worker key: use the api_key /workers/register returned for this worker."
	case response.StatusCode == http.StatusNotFound && failure.Error == "worker_not_found":
		return "BeamCore has no registered worker for this API key: register the worker with /workers/register first."
	case response.StatusCode == http.StatusTooManyRequests:
		seconds := failure.RetryAfterSeconds
		if seconds <= 0 {
			seconds, _ = strconv.Atoi(strings.TrimSpace(response.Header.Get("Retry-After")))
		}
		return "Too many human verification requests for this worker: try again " + retryText(seconds) + "."
	case response.StatusCode == http.StatusServiceUnavailable:
		return "Human verification is unavailable on BeamCore right now: try again later."
	case failure.Error != "":
		return fmt.Sprintf("BeamCore refused the request: %s (HTTP %d).", failure.Error, response.StatusCode)
	default:
		return fmt.Sprintf("BeamCore answered %s.", response.Status)
	}
}

func expiryText(expiresAt, now time.Time) string {
	text := expiresAt.Local().Format("2006-01-02 15:04 MST")
	remaining := expiresAt.Sub(now)
	if remaining <= 0 {
		return text
	}
	switch minutes := int(remaining.Round(time.Minute) / time.Minute); {
	case minutes < 1:
		return text + " (in less than a minute)"
	case minutes == 1:
		return text + " (in 1 minute)"
	case minutes < 120:
		return fmt.Sprintf("%s (in %d minutes)", text, minutes)
	default:
		return fmt.Sprintf("%s (in %d hours)", text, (minutes+30)/60)
	}
}

func retryText(seconds int) string {
	switch {
	case seconds <= 0:
		return "later"
	case seconds == 1:
		return "in 1 second"
	case seconds < 120:
		return fmt.Sprintf("in %d seconds", seconds)
	default:
		return fmt.Sprintf("in %d minutes", (seconds+59)/60)
	}
}
