package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const humanVerificationWarningWindow = 7 * 24 * time.Hour

type humanVerification struct {
	Status        string `json:"status"`
	EligibleUntil string `json:"eligible_until"`
}

func logHumanVerification(ctx context.Context, apiURL, hotkey, apiKey string, logf func(string, ...any)) {
	hotkey, apiKey = strings.TrimSpace(hotkey), strings.TrimSpace(apiKey)
	if hotkey == "" || apiKey == "" {
		return
	}
	if strings.TrimSpace(apiURL) == "" {
		logf("human verification: status not read; set BEAM_PUBLIC_API_URL (or --beamcore-public-api-url) to read it")
		return
	}
	status, err := readHumanVerification(ctx, apiURL, hotkey, apiKey)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			logf("human verification: status not read: %v", err)
		}
	case status != nil:
		logf("%s", humanVerificationLine(*status, time.Now()))
	}
}

func readHumanVerification(ctx context.Context, apiURL, hotkey, apiKey string) (*humanVerification, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	endpoint := strings.TrimRight(strings.TrimSpace(apiURL), "/") + "/orchestrators/" + url.PathEscape(hotkey)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+apiKey)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &failure) == nil && failure.Error != "" {
			return nil, fmt.Errorf("BeamCore answered %s (HTTP %d)", failure.Error, response.StatusCode)
		}
		return nil, fmt.Errorf("BeamCore answered %s", response.Status)
	}
	var answer struct {
		HumanVerification *humanVerification `json:"human_verification"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("BeamCore answered with a response that is not JSON: %w", err)
	}
	return answer.HumanVerification, nil
}

func humanVerificationLine(status humanVerification, now time.Time) string {
	const penalty = "emission weight is ×0.5 until a YanezYID is verified with beam-orchestrator human-verify"
	eligibleUntil, untilErr := time.Parse(time.RFC3339, status.EligibleUntil)
	switch status.Status {
	case "verified":
		if untilErr != nil {
			return "human verification: verified"
		}
		line := "human verification: verified, eligible until " + expiryText(eligibleUntil, now)
		if eligibleUntil.Sub(now) <= humanVerificationWarningWindow {
			return "WARNING: " + line + "; verify the YanezYID again with beam-orchestrator human-verify to keep the full emission weight"
		}
		return line
	case "expired":
		if untilErr != nil {
			return "WARNING: human verification: expired; " + penalty
		}
		return "WARNING: human verification: expired " + expiryText(eligibleUntil, now) + "; " + penalty
	case "unverified":
		return "WARNING: human verification: unverified; " + penalty
	default:
		return fmt.Sprintf("human verification: status %q", status.Status)
	}
}
