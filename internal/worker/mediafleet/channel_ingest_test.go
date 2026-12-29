package mediafleet

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	"github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func ingestWorker() Config {
	return Config{WorkerID: "worker-ingest-1", Roles: []string{"media.ingest"}, Region: "enam", EgressMbps: 1000, IngressMbps: 500,
		PublicIP: "203.0.113.7", UDPPortMin: 50000, UDPPortMax: 50199, HTTPSAddr: ":443", RTMPPort: 1935, RTMPSPort: 1936, SRTPort: 9000}
}

func TestIngestWorkerReportsChannelIngest(t *testing.T) {
	fleet, err := New(context.Background(), ingestWorker())
	if err != nil {
		t.Fatal(err)
	}
	capacity := fleet.Capacity()
	if capacity == nil || !slices.Equal(capacity.Features, []string{mediacontracts.WorkerFeatureChannelIngest, mediacontracts.WorkerFeatureMediaRecord, contracts.MediaWorkerFeatureLoadMetrics}) {
		t.Fatalf("ingest Worker features: %+v, want [channel_ingest media_record media_load_metrics]", capacity)
	}
	if err := contracts.ValidateWorkerMediaCapacity(*capacity); err != nil {
		t.Fatalf("ingest Worker capacity: %v", err)
	}
	config := ingestWorker()
	config.Roles = []string{"media.sfu"}
	fleet, err = New(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	if capacity := fleet.Capacity(); capacity == nil || !slices.Equal(capacity.Features, []string{mediacontracts.WorkerFeatureMediaBots, mediacontracts.WorkerFeatureMediaRecord, contracts.MediaWorkerFeatureLoadMetrics}) {
		t.Fatalf("an sfu-only Worker reports features %v, want [media_bots media_record media_load_metrics]", capacity.Features)
	}
	config.Roles = []string{"media.ingest", "media.relay"}
	fleet, err = New(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	capacity = fleet.Capacity()
	if !slices.Equal(capacity.Features, []string{mediacontracts.WorkerFeatureChannelIngest, mediacontracts.WorkerFeatureMediaBots,
		mediacontracts.WorkerFeatureMediaRecord, contracts.MediaWorkerFeatureLoadMetrics}) {
		t.Fatalf("an ingest and relay Worker reports features %v", capacity.Features)
	}
	if err := contracts.ValidateWorkerMediaCapacity(*capacity); err != nil {
		t.Fatalf("ingest and relay Worker capacity: %v", err)
	}

	config.Roles = []string{"media.transcode"}
	if fleet, err = New(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	if features := fleet.Capacity().Features; !slices.Equal(features, []string{mediacontracts.WorkerFeatureMediaBots, mediacontracts.WorkerFeatureMediaRecord, contracts.MediaWorkerFeatureLoadMetrics}) {
		t.Fatalf("a transcode Worker reports features %v", features)
	}

	config.Roles = []string{"media.ingest"}
	if fleet, err = New(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	if features := fleet.Capacity().Features; !slices.Equal(features, []string{mediacontracts.WorkerFeatureChannelIngest, mediacontracts.WorkerFeatureMediaRecord, contracts.MediaWorkerFeatureLoadMetrics}) {
		t.Fatalf("an ingest Worker reports features %v", features)
	}
}

func TestCapacityFeaturesValidated(t *testing.T) {
	fleet, err := New(context.Background(), ingestWorker())
	if err != nil {
		t.Fatal(err)
	}
	base := *fleet.Capacity()
	for _, test := range []struct {
		name     string
		features []string
		valid    bool
	}{
		{"unknown feature (readers ignore it)", []string{"channel_ingest", "future.feature_2"}, true},
		{"repeated", []string{"channel_ingest", "channel_ingest"}, false},
		{"bad characters", []string{"Channel-Ingest"}, false},
		{"too long", []string{strings.Repeat("a", 65)}, false},
		{"too many", strings.Split("a,b,c,d,e,f,g,h,i,j,k,l,m,n,o,p,q", ","), false},
	} {
		capacity := base
		capacity.Features = test.features
		if err := contracts.ValidateWorkerMediaCapacity(capacity); (err == nil) != test.valid {
			t.Errorf("%s: %v, want valid %v", test.name, err, test.valid)
		}
	}
}

func TestNoCertificateForIngestNames(t *testing.T) {
	sent := &sentRequests{}
	certs, err := newCertificates("worker-ingest-1", "", sent.send)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"x-abcdefghijklmnopqrstuvwxyz234567.ingest.example.net", "0123456789abcdefghijklmnop.ingest.example.net"} {
		if err := certs.Ensure(host); err == nil {
			t.Errorf("Ensure(%s) accepted an ingest name", host)
		}
	}
	if sent.count() != 0 || len(certs.Hostnames()) != 0 {
		t.Fatalf("ingest names asked %d certificates, hold %v", sent.count(), certs.Hostnames())
	}
	if err := certs.Ensure("worker-ingest-1.edge.example.net"); err != nil || sent.count() != 1 {
		t.Fatalf("edge host: %v, %d requests", err, sent.count())
	}
}

func TestStoredSessionIngestHostRetired(t *testing.T) {
	dir := t.TempDir()
	sent := &sentRequests{}
	certs, err := newCertificates("worker-ingest-1", dir, sent.send)
	if err != nil {
		t.Fatal(err)
	}
	if err := certs.Ensure(edgeHost); err != nil {
		t.Fatal(err)
	}
	ingestHost := "x-abcdefghijklmnopqrstuvwxyz234567.ingest.example.net"
	keyPEM, err := os.ReadFile(filepath.Join(dir, "media-certs", edgeHost+".key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{ingestHost + ".key", ingestHost + ".pem"} {
		if err := os.WriteFile(filepath.Join(dir, "media-certs", name), keyPEM, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	orphan := "x-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz.ingest.example.net.pem"
	if err := os.WriteFile(filepath.Join(dir, "media-certs", orphan), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	certs, err = newCertificates("worker-ingest-1", dir, sent.send)
	if err != nil {
		t.Fatal(err)
	}
	if hosts := certs.Hostnames(); !slices.Equal(hosts, []string{edgeHost}) {
		t.Fatalf("hosts after restart %v, want only the edge host", hosts)
	}
	if _, err := os.Stat(filepath.Join(dir, "media-certs", edgeHost+".key")); err != nil {
		t.Fatalf("edge host key: %v", err)
	}
	for _, name := range []string{ingestHost + ".key", ingestHost + ".pem", orphan} {
		if _, err := os.Stat(filepath.Join(dir, "media-certs", name)); !os.IsNotExist(err) {
			t.Fatalf("%s still stored: %v", name, err)
		}
	}
}
