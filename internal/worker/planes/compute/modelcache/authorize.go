package modelcache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/Beam-Network/beam/internal/modelserve"
)

func authorize(ctx context.Context, hf *modelserve.HuggingFace, hub modelserve.Hub, source modelserve.ModelSource) error {
	if !slices.Contains(hf.HubOrigins, hub.Endpoint) {
		return &modelserve.Error{Code: modelserve.CodeForbidden,
			Message: fmt.Sprintf("this host does not download from the Beam Hub %s", hub.Endpoint)}
	}
	origin, err := url.Parse(hub.Endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || strings.Trim(origin.Path, "/") != "" {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: "the Beam Hub endpoint must be an https origin"}
	}
	if len(source.Files) == 0 {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: "a private model names its files"}
	}
	client := http.DefaultClient
	if hf.Client != nil {
		client = hf.Client
	}
	once := *client
	once.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if request.URL.Scheme != "https" {
			return errors.New("a Beam Hub redirects to https only")
		}
		if !strings.EqualFold(request.URL.Host, origin.Host) {
			request.Header.Del("Authorization")
		}
		return nil
	}
	for _, file := range source.Files {
		if err := probe(ctx, &once, hub, source, file.Path); err != nil {
			return err
		}
	}
	return nil
}

func probe(ctx context.Context, client *http.Client, hub modelserve.Hub, source modelserve.ModelSource, path string) error {
	escaped := make([]string, 0, 4)
	for _, part := range strings.Split(path, "/") {
		escaped = append(escaped, url.PathEscape(part))
	}
	address := fmt.Sprintf("%s/%s/resolve/%s/%s", hub.Endpoint, source.Repo, source.Revision, strings.Join(escaped, "/"))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return &modelserve.Error{Code: modelserve.CodeInputInvalid, Message: "invalid Beam Hub URL"}
	}
	request.Header.Set("Range", "bytes=0-0")
	request.Header.Set("Authorization", "Bearer "+hub.Token)
	request.Header.Set("User-Agent", "beam-agent")
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &modelserve.Error{Code: modelserve.CodeHFDownloadFailed, Retryable: true,
			Message: fmt.Sprintf("ask the Beam Hub about a private model: %v", redact(err))}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	_ = response.Body.Close()
	switch status := response.StatusCode; {
	case status >= 200 && status < 300:
		return nil
	case status >= 500:
		return &modelserve.Error{Code: modelserve.CodeHFDownloadFailed, Retryable: true,
			Message: fmt.Sprintf("ask the Beam Hub about a private model: HTTP %d", status)}
	default:
		return &modelserve.Error{Code: modelserve.CodeHFGated,
			Message: fmt.Sprintf("the model is private on the Beam Hub and this key does not read it (HTTP %d)", status)}
	}
}

func redact(err error) string {
	if urlErr, ok := err.(*url.Error); ok {
		return urlErr.Err.Error()
	}
	return err.Error()
}
