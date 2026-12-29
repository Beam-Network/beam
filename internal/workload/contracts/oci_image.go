package contracts

import (
	"errors"
	"regexp"
	"strings"
)

var ociDigestSuffix = regexp.MustCompile(`@sha256:[a-f0-9]{64}$`)

func OCIImageReference(image string) (qualified, registry, digest string, err error) {
	if strings.ContainsAny(image, " \t\r\n") || !ociDigestSuffix.MatchString(image) {
		return "", "", "", errors.New("OCI action image must be pinned by sha256 digest")
	}
	at := strings.LastIndex(image, "@")
	name, digest := image[:at], image[at+1:]
	if name == "" || strings.Contains(name, "@") {
		return "", "", "", errors.New("OCI action image reference is invalid")
	}
	registry, path := "docker.io", name
	if first, rest, found := strings.Cut(name, "/"); found &&
		(strings.ContainsAny(first, ".:") || first == "localhost") {
		registry, path = first, rest
	}
	if registry == "docker.io" || registry == "index.docker.io" {
		registry = "docker.io"
		if !strings.Contains(path, "/") {
			path = "library/" + path
		}
	}
	if path == "" {
		return "", "", "", errors.New("OCI action image reference is invalid")
	}
	return registry + "/" + path + "@" + digest, strings.ToLower(registry), digest, nil
}
