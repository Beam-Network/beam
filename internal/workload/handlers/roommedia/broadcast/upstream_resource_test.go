package broadcast

import "testing"

func TestUpstreamResourceKeepsTheEndpointOrigin(t *testing.T) {
	const endpoint = "https://parent.example:8443/v1/pull/session"
	for _, test := range []struct{ location, want string }{
		{"", ""},
		{"/v1/pull/session/resource-1", "https://parent.example:8443/v1/pull/session/resource-1"},
		{"resource-1", "https://parent.example:8443/v1/pull/resource-1"},
		{"https://PARENT.example:8443/v1/pull/session/resource-1", "https://PARENT.example:8443/v1/pull/session/resource-1"},
		{"https://elsewhere.example/v1/pull/session/resource-1", ""},
		{"https://parent.example:9443/resource", ""},
		{"http://parent.example:8443/resource", ""},
		{"//127.0.0.1:8780/control", ""},
		{"http://169.254.169.254/latest/meta-data/", ""},
	} {
		if got := UpstreamResource(endpoint, test.location); got != test.want {
			t.Fatalf("UpstreamResource(%q) = %q, want %q", test.location, got, test.want)
		}
	}
}
