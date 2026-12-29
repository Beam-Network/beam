package mediafleet

import (
	"strings"
	"testing"
)

func packageWorker() Config {
	return Config{WorkerID: "worker-1", Roles: []string{"media.sfu", "media.relay", "media.package"}, Region: "enam", EgressMbps: 1000,
		PublicIP: "203.0.113.7", UDPPortMin: 50000, UDPPortMax: 50199, HTTPSAddr: ":443"}
}

func TestPackageRoleNeedsDVRStore(t *testing.T) {
	err := packageWorker().Validate()
	if err == nil || !strings.Contains(err.Error(), "media.package needs --media-cache-dir") {
		t.Fatalf("a package Worker without --media-cache-dir: %v, want a refusal naming the DVR store", err)
	}
	config := packageWorker()
	config.CacheDir = t.TempDir()
	if err := config.Validate(); err != nil {
		t.Fatalf("a package Worker with its DVR store: %v", err)
	}
}

func TestRealtimeRolesNeedNoCache(t *testing.T) {
	config := packageWorker()
	config.Roles = []string{"media.sfu", "media.relay"}
	if err := config.Validate(); err != nil {
		t.Fatalf("an sfu Worker without a cache: %v", err)
	}
}
