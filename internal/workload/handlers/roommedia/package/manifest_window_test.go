package packager

import (
	"fmt"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func feedParts(t *testing.T, rend *rendition, count int) {
	t.Helper()
	if err := rend.setInit(testInit(t)); err != nil {
		t.Fatal(err)
	}
	for index := range count {
		if err := rend.addFragment(testFragment(t, index, 500*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
}

func completeSegmentList(rend *rendition) []*segment {
	rend.mu.Lock()
	defer rend.mu.Unlock()
	var complete []*segment
	for _, seg := range rend.segments {
		if seg.complete {
			complete = append(complete, seg)
		}
	}
	return complete
}

func TestManifestListsEveryPartOfItsWindow(t *testing.T) {
	rend := newRendition("source", true, 2_000, 500, 7_200, 6, "", nil)
	feedParts(t, rend, 4*24)
	complete := completeSegmentList(rend)
	if len(complete) <= mc.ManifestLiveWindowSegments+1 {
		t.Fatalf("%d complete segments, want more than %d", len(complete), mc.ManifestLiveWindowSegments+1)
	}
	newest := complete[len(complete)-1]
	evicted := complete[len(complete)-1-partRetentionSegments]
	if len(evicted.parts) != 4 {
		t.Fatalf("segment %d keeps %d parts, want their 4 hashes", evicted.msn, len(evicted.parts))
	}

	rend.mu.Lock()
	_, last, _, entries, err := rend.manifestWindow(evicted.msn)
	rend.mu.Unlock()
	if err != nil || last != evicted.msn {
		t.Fatalf("window at %d: last %d, %v", evicted.msn, last, err)
	}
	listed := 0
	for _, entry := range entries {
		if entry.MSN != evicted.msn || entry.Part == nil {
			continue
		}
		p := evicted.parts[*entry.Part]
		if entry.SHA256 != p.sha || entry.Bytes != p.bytes || entry.Bytes <= 0 || p.data != nil {
			t.Fatalf("part %s: sha %q bytes %d, stored sha %q bytes %d, bytes kept %v", entry.URI, entry.SHA256,
				entry.Bytes, p.sha, p.bytes, p.data != nil)
		}
		listed++
	}
	if listed != 4 {
		t.Fatalf("the manifest at %d lists %d of its 4 parts", evicted.msn, listed)
	}

	evictedPart, retainedPart := fmt.Sprintf("seg_%d.0.m4s", evicted.msn), fmt.Sprintf("seg_%d.0.m4s", newest.msn)
	if _, ok := rend.object(evictedPart); ok {
		t.Fatalf("%s is served after its bytes were dropped", evictedPart)
	}
	if body, ok := rend.object(retainedPart); !ok || len(body) == 0 {
		t.Fatalf("%s is not served", retainedPart)
	}
	body, err := rend.playlist(false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), evictedPart) || !strings.Contains(string(body), retainedPart) {
		t.Fatalf("the playlist lists %s: %v, %s: %v", evictedPart, strings.Contains(string(body), evictedPart),
			retainedPart, strings.Contains(string(body), retainedPart))
	}

	outside := complete[len(complete)-1-mc.ManifestLiveWindowSegments]
	if len(outside.parts) != 0 {
		t.Fatalf("segment %d, past the live window, keeps %d part hashes", outside.msn, len(outside.parts))
	}
}
