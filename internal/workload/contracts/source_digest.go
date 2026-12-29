package contracts

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

var SourceDigestAlgorithms = []string{"sha1", "sha256"}

type SourceDigest struct {
	Source HTTPEndpoint `json:"source"`
	Size   int64        `json:"size"`
}

func (digest SourceDigest) Validate() error {
	parsed, err := url.Parse(digest.Source.URL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("source digest requires an absolute source URL")
	}
	if ip := net.ParseIP(parsed.Hostname()); parsed.Scheme != "https" && !(parsed.Scheme == "http" && ip != nil && ip.IsLoopback()) {
		return errors.New("source digest requires a TLS source outside loopback")
	}
	for key := range digest.Source.Headers {
		if strings.EqualFold(key, "Range") {
			return errors.New("source digest reads the whole object and takes no Range header")
		}
	}
	if digest.Size < 1 {
		return errors.New("source digest requires a positive size")
	}
	return nil
}
