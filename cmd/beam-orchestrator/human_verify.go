package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type humanVerifyReply struct {
	RequestID string `json:"request_id"`
	Kind      string `json:"kind"`
	VerifyURL string `json:"verify_url"`
	ExpiresAt string `json:"expires_at"`
	Push      string `json:"push"`
}

func humanVerifyCommand(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("human-verify", flag.ContinueOnError)
	flags.SetOutput(stderr)
	apiURL := flags.String("beamcore-public-api-url", os.Getenv("BEAM_PUBLIC_API_URL"), "BeamCore Public API URL the orchestrator registered with")
	apiKey := flags.String("api-key", os.Getenv("BEAMCORE_NATS_PASSWORD"), "the orchestrator's BeamCore API key, the api_key /orchestrators/register returned")
	newPerson := flags.Bool("new-person", false, "enroll a new person instead of re-verifying the person bound to this orchestrator")
	asJSON := flags.Bool("json", false, "print BeamCore's response as JSON")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "usage: beam-orchestrator human-verify [--new-person] [--json] [--beamcore-public-api-url URL] [--api-key KEY]")
		fmt.Fprintln(stderr, "Reads the BeamCore Public API URL from BEAM_PUBLIC_API_URL and the orchestrator API key (the api_key /orchestrators/register returned) from BEAMCORE_NATS_PASSWORD.")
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
		fmt.Fprintln(stderr, "human-verify: set BEAM_PUBLIC_API_URL (or --beamcore-public-api-url) to the BeamCore Public API URL the orchestrator registered with.")
		return 2
	}
	key := strings.TrimSpace(*apiKey)
	if key == "" {
		fmt.Fprintln(stderr, "human-verify: set BEAMCORE_NATS_PASSWORD (or --api-key) to the api_key /orchestrators/register returned for this orchestrator.")
		return 2
	}

	payload := []byte("{}")
	if *newPerson {
		payload = []byte(`{"kind":"enroll"}`)
	}
	endpoint := strings.TrimRight(base.String(), "/") + "/orchestrators/human-verification"
	request, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintf(stderr, "human-verify: %v\n", err)
		return 1
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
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
		_, _ = stdout.Write(bytes.TrimSpace(body))
		fmt.Fprintln(stdout)
		return 0
	}

	fmt.Fprintln(stdout, "Human verification link for this orchestrator:")
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "  Link:    "+reply.VerifyURL)
	fmt.Fprintln(stdout, "  Expires: "+expiryText(expiresAt, time.Now()))
	fmt.Fprintln(stdout)
	if reply.Kind == "reverify" {
		fmt.Fprintln(stdout, "Send this link to the person bound to this orchestrator. They open it, scan the QR code with the YanezYID app and complete a face scan.")
		if reply.Push == "sent" {
			fmt.Fprintln(stdout, "A notification was sent to the bound person's phone.")
		}
	} else {
		fmt.Fprintln(stdout, "Send this link to the person who operates this orchestrator. They open it, scan the QR code with the YanezYID app and complete a face scan.")
	}
	return 0
}

func humanVerifyFailure(response *http.Response, body []byte) string {
	var failure struct {
		Error             string `json:"error"`
		RetryAfterSeconds int    `json:"retry_after_seconds"`
	}
	_ = json.Unmarshal(body, &failure)
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return "BeamCore rejected the API key: set BEAMCORE_NATS_PASSWORD to the api_key /orchestrators/register returned for this orchestrator."
	case response.StatusCode == http.StatusForbidden && failure.Error == "orchestrator_key_required":
		return "This API key is not an orchestrator key: use the api_key /orchestrators/register returned for this orchestrator."
	case response.StatusCode == http.StatusNotFound && failure.Error == "orchestrator_not_found":
		return "BeamCore has no registered orchestrator for this API key: register the orchestrator with /orchestrators/register first."
	case response.StatusCode == http.StatusTooManyRequests:
		seconds := failure.RetryAfterSeconds
		if seconds <= 0 {
			seconds, _ = strconv.Atoi(strings.TrimSpace(response.Header.Get("Retry-After")))
		}
		return "Too many human verification requests for this orchestrator: try again " + retryText(seconds) + "."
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
	case minutes < 48*60:
		return fmt.Sprintf("%s (in %d hours)", text, (minutes+30)/60)
	default:
		return fmt.Sprintf("%s (in %d days)", text, (minutes+12*60)/(24*60))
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
