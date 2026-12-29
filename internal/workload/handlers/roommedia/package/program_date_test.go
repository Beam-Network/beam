package packager

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

var programDateT0 = time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)

func after(seconds float64) time.Time {
	return programDateT0.Add(time.Duration(seconds * float64(time.Second)))
}

func programDates(t *testing.T, playlist string) map[string]time.Time {
	t.Helper()
	dates := map[string]time.Time{}
	var pending *time.Time
	for _, line := range strings.Split(playlist, "\n") {
		switch {
		case strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"):
			date, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"))
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			pending = &date
		case strings.HasPrefix(line, "seg_"):
			if pending == nil {
				t.Fatalf("%s has no EXT-X-PROGRAM-DATE-TIME:\n%s", line, playlist)
			}
			dates[line], pending = *pending, nil
		}
	}
	return dates
}

func wantDate(t *testing.T, dates map[string]time.Time, uri string, want time.Time) {
	t.Helper()
	got, ok := dates[uri]
	if !ok {
		t.Fatalf("%s is not listed", uri)
	}
	if diff := got.Sub(want); diff < -time.Millisecond || diff > time.Millisecond {
		t.Fatalf("%s: date %s, want %s", uri, got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

func TestLivePlaylistsCarryProgramDates(t *testing.T) {
	video := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	audio := newRendition("audio", false, 2_000, 500, 7_200, 3, "", nil)
	clock := &programClock{}
	video.clock, audio.clock = clock, clock
	if err := video.setInit(testInit(t)); err != nil {
		t.Fatal(err)
	}
	if err := audio.setInit(testAudioInit(t)); err != nil {
		t.Fatal(err)
	}
	sequence := 0
	for i, fragment := range videoRun(t, &sequence, 0, 12) {
		at := float64(i) * 0.5

		if err := video.addFragmentAt(fragment, after(at+0.5+0.3)); err != nil {
			t.Fatal(err)
		}
		if err := audio.addFragmentAt(cmafFragment(t, 1000+i, uint64(at*48_000+0.5), 24_000, true), after(at+0.5+0.35)); err != nil {
			t.Fatal(err)
		}
	}

	for _, rend := range []*rendition{video, audio} {
		dates := programDates(t, playlistText(t, rend, false))
		complete := 0
		for _, seg := range rend.segments {
			if seg.complete {
				complete++
				wantDate(t, dates, fmt.Sprintf("seg_%d.m4s", seg.msn), after(0.3+seg.end-seg.duration))
			}
		}
		if complete < 4 || len(dates) != complete {
			t.Fatalf("%s: %d dated of %d complete segments", rend.id, len(dates), complete)
		}
	}
}

func TestProgramDateFollowsArrivalAcrossAJump(t *testing.T) {
	rend := newRendition("720p", true, 2_000, 500, 7_200, 3, "", nil)
	if err := rend.setInit(testInit(t)); err != nil {
		t.Fatal(err)
	}
	sequence := 0
	feed := func(from, to, arriveFrom float64) {
		for i, fragment := range videoRun(t, &sequence, from, to) {
			if err := rend.addFragmentAt(fragment, after(arriveFrom+float64(i)*0.5+0.5+0.3)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := rend.addFragmentAt(videoRun(t, &sequence, 0, 0.5)[0], after(2.8)); err != nil {
		t.Fatal(err)
	}
	feed(0.5, 6, 0.5)

	feed(100, 106, 6)
	feed(60, 66, 12)
	dates := programDates(t, playlistText(t, rend, false))
	wantDate(t, dates, "seg_0.m4s", after(2.3))
	wantDate(t, dates, "seg_1.m4s", after(2.3))
	wantDate(t, dates, "seg_2.m4s", after(4.3))
	wantDate(t, dates, "seg_3.m4s", after(6.3))
	wantDate(t, dates, "seg_4.m4s", after(8.3))
	wantDate(t, dates, "seg_6.m4s", after(12.3))
	wantDate(t, dates, "seg_7.m4s", after(14.3))
}
