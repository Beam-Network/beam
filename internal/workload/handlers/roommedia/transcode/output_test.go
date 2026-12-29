package transcode

import (
	"bytes"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	mp4codecs "github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

func received(sub *outputSub) [][]byte {
	var got [][]byte
	for {
		select {
		case fragment := <-sub.queue:
			got = append(got, fragment.Data)
		default:
			return got
		}
	}
}

func same(got [][]byte, want ...[]byte) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !bytes.Equal(got[i], want[i]) {
			return false
		}
	}
	return true
}

func TestNewRunSendsTheInitAgainBeforeItsFirstFragment(t *testing.T) {
	init := []byte("init-v1")
	out := newOutput("source", true)
	out.newRun()
	out.setInit(init)
	initial, sub := out.subscribe(nil)
	if !bytes.Equal(initial, init) {
		t.Fatalf("subscription init %q", initial)
	}
	first := []byte("run1-key")
	out.push(Fragment{Data: first, Independent: true})
	if got := received(sub); !same(got, first) {
		t.Fatalf("first run: %q", got)
	}

	out.newRun()
	out.setInit(init)
	second := []byte("run2-key")
	out.push(Fragment{Data: second, Independent: true})
	more := []byte("run2-part")
	out.push(Fragment{Data: more})
	if got := received(sub); !same(got, init, second, more) {
		t.Fatalf("second run: %q, want the init again, then its fragments", got)
	}

	if _, late := out.subscribe(nil); !same(received(late), second, more) {
		t.Fatal("a new child replays the previous run")
	}

	out.newRun()
	changed := []byte("init-v2")
	out.setInit(changed)
	third := []byte("run3-key")
	out.push(Fragment{Data: third, Independent: true})
	if got := received(sub); !same(got, changed, third) {
		t.Fatalf("third run: %q, want the new init once, then its fragment", got)
	}
}

func TestNewRunResetsTheAudioReplay(t *testing.T) {
	init := []byte("aac")
	out := newOutput("audio", false)
	out.setInit(init)
	out.push(Fragment{Data: []byte("a1"), Independent: true})
	out.push(Fragment{Data: []byte("a2"), Independent: true})
	out.newRun()
	out.push(Fragment{Data: []byte("b1"), Independent: true})
	_, late := out.subscribe(nil)
	if got := received(late); !same(got, []byte("b1")) {
		t.Fatalf("a new child replays %q", got)
	}
}

func TestALaterRunWithOtherParameterSetsSendsANewInit(t *testing.T) {
	decode := func(text string) []byte {
		data, err := hex.DecodeString(text)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	filler := decode("6742c01f8c8d402802dd8080f08846a0")
	camera := decode("6742c01f8c8d402802dd80b502020507844235")
	pps := decode("68ce3c80")
	idr, inter := decode("65888400"), decode("419a00")
	initOf := func(sps []byte) []byte {
		init, err := marshalInit(&fmp4.InitTrack{ID: 1, TimeScale: 90000, Codec: &mp4codecs.H264{SPS: sps, PPS: pps}})
		if err != nil {
			t.Fatal(err)
		}
		return init
	}
	out := newOutput("720p", true)

	run := func(sps []byte, at int64, subscribe bool) *outputSub {
		out.newRun()
		fragmenter := &videoFragmenter{out: out, partTicks: 90_000}
		fragmenter.write(at, at, [][]byte{sps, pps, idr})
		var sub *outputSub
		if subscribe {
			var initial []byte
			initial, sub = out.subscribe(nil)
			if !bytes.Equal(initial, initOf(sps)) {
				t.Fatal("the first run's init is not the session's")
			}
		}
		fragmenter.write(at+3000, at+3000, [][]byte{inter})
		fragmenter.write(at+6000, at+6000, [][]byte{sps, pps, idr})
		return sub
	}
	sub := run(filler, 0, true)
	first := received(sub)
	if len(first) != 1 {
		t.Fatalf("filler run: %d fragments, want 1", len(first))
	}
	run(camera, 180_000, false)
	got := received(sub)
	if len(got) != 2 || !bytes.Equal(got[0], initOf(camera)) || bytes.Equal(got[1], first[0]) {
		t.Fatalf("camera run: %d items, want its new init then its fragment", len(got))
	}
	if _, late := out.subscribe(nil); !same(received(late), got[1]) {
		t.Fatal("a new child does not start from the camera run")
	}
}

func TestARunsLastVideoFrameLastsUntilTheRunsEnd(t *testing.T) {
	sps, pps := mustHex(t, "6742c01f8c8d402802dd8080f08846a0"), mustHex(t, "68ce3c80")
	idr, inter := mustHex(t, "65888400"), mustHex(t, "419a00")
	const segment, target = 180_000, 270_000
	for _, test := range []struct {
		name string

		keys []int64
		end  int64
		want int64
	}{
		{"until the audio's end", []int64{0}, 90_000 + 180_000 - 1000, 90_000 + 180_000 - 1000},
		{"its segment within the target", []int64{0}, 90_000 + 400_000, target - 90},
		{"a key frame within the segment starts none", []int64{0, 90_000}, 90_000 + 400_000, target - 90},
		{"one frame when the end is before", []int64{0}, 90_000, 93_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			out := newOutput("720p", true)
			var written time.Duration
			out.encoded = func(duration time.Duration) { written += duration }
			fragmenter := &videoFragmenter{out: out, partTicks: 90_000, segmentTicks: segment, targetTicks: target}
			for dts := int64(0); dts <= 90_000; dts += 3000 {
				au := [][]byte{inter}
				if slices.Contains(test.keys, dts) {
					au = [][]byte{sps, pps, idr}
				}
				fragmenter.write(dts, dts, au)
			}
			if end := fragmenter.end(); end != 93_000 {
				t.Fatalf("end %d, want 93000: the last frame lasts as long as the one before", end)
			}
			fragmenter.finish(test.end)
			if want := time.Duration(test.want) * time.Second / 90_000; written != want {
				t.Fatalf("the run's video lasts %v, want %v", written, want)
			}
		})
	}
}

func mustHex(t *testing.T, text string) []byte {
	t.Helper()
	data, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
