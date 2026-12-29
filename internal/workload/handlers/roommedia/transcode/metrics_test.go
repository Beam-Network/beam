package transcode

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Beam-Network/beam/internal/workload/contracts"
	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
	"github.com/Beam-Network/beam/internal/workload/handlers/roommedia/broadcast"
)

func show(fps *float64) string {
	if fps == nil {
		return "none"
	}
	return strconv.FormatFloat(*fps, 'f', -1, 64)
}

func feedFrames(metrics *encoderMetrics, rendition string, from time.Time, seconds, fps int) {
	for second := 0; second < seconds; second++ {
		for frame := 0; frame < fps; frame++ {
			metrics.frame(rendition, from.Add(time.Duration(second)*time.Second+time.Duration(frame)*time.Second/time.Duration(fps)))
		}
	}
}

func TestEncoderFPSIsTheSlowestRenditionOverTheWindow(t *testing.T) {
	ladder := mc.TranscodeLadder{Video: []mc.VideoRendition{{RenditionID: "720p"}, {RenditionID: "360p"}},
		Audio: []mc.AudioRendition{{RenditionID: "audio"}}}
	metrics := newEncoderMetrics(&ladder)
	start := time.Unix(1_800_000_000, 0)
	if metrics.fps(start) != nil {
		t.Fatal("encoder_fps before any encoder run")
	}
	metrics.runStarted(start)
	feedFrames(metrics, "720p", start, 9, 30)
	feedFrames(metrics, "360p", start, 9, 25)
	feedFrames(metrics, "audio", start, 9, 50)
	if fps := metrics.fps(start.Add(9*time.Second + 500*time.Millisecond)); fps != nil {
		t.Fatalf("encoder_fps %v after 9 s of frames, want none until the window is full", *fps)
	}
	feedFrames(metrics, "720p", start.Add(9*time.Second), 1, 30)
	feedFrames(metrics, "360p", start.Add(9*time.Second), 1, 25)
	if fps := metrics.fps(start.Add(10 * time.Second)); fps == nil || *fps != 25 {
		t.Fatalf("encoder_fps %s, want 25 (the slower rendition)", show(fps))
	}

	feedFrames(metrics, "720p", start.Add(10*time.Second), 2, 30)
	feedFrames(metrics, "360p", start.Add(10*time.Second), 1, 25)
	feedFrames(metrics, "360p", start.Add(11*time.Second), 1, 24)
	if fps := metrics.fps(start.Add(12*time.Second + 300*time.Millisecond)); fps == nil || *fps != 24.9 {
		t.Fatalf("encoder_fps %s, want 24.9", show(fps))
	}

	feedFrames(metrics, "720p", start.Add(12*time.Second), 11, 30)
	if fps := metrics.fps(start.Add(23 * time.Second)); fps == nil || *fps != 0 {
		t.Fatalf("encoder_fps %s with a stalled rendition, want 0", show(fps))
	}

	metrics.runEnded(start.Add(23 * time.Second))
	if fps := metrics.fps(start.Add(24 * time.Second)); fps != nil {
		t.Fatalf("encoder_fps %v while no encoder runs", *fps)
	}
	metrics.runStarted(start.Add(25 * time.Second))
	feedFrames(metrics, "720p", start.Add(25*time.Second), 10, 30)
	feedFrames(metrics, "360p", start.Add(25*time.Second), 10, 30)
	if fps := metrics.fps(start.Add(35 * time.Second)); fps == nil || *fps != 30 {
		t.Fatalf("encoder_fps %s across a layout switch, want 30", show(fps))
	}
	metrics.runEnded(start.Add(35 * time.Second))
	metrics.runStarted(start.Add(41 * time.Second))
	feedFrames(metrics, "720p", start.Add(41*time.Second), 5, 30)
	feedFrames(metrics, "360p", start.Add(41*time.Second), 5, 30)
	if fps := metrics.fps(start.Add(46 * time.Second)); fps != nil {
		t.Fatalf("encoder_fps %v 5 s into a run after a 6 s pause, want none until the window is full", *fps)
	}

	for name, other := range map[string]mc.TranscodeLadder{
		"source":     {Video: []mc.VideoRendition{{RenditionID: "source", Passthrough: true}}, Audio: []mc.AudioRendition{{RenditionID: "audio"}}},
		"audio-only": {Audio: []mc.AudioRendition{{RenditionID: "audio"}}},
	} {
		metrics := newEncoderMetrics(&other)
		metrics.runStarted(start)
		feedFrames(metrics, "source", start, 12, 30)
		var load mc.NodeLoad
		metrics.fill(start.Add(12*time.Second), &load)
		if load.EncoderFPS != nil || load.EncoderErrors == nil || *load.EncoderErrors != 0 {
			t.Fatalf("%s ladder: encoder_fps %v, encoder_errors %v; want none and 0", name, load.EncoderFPS, load.EncoderErrors)
		}
	}
}

func scriptedEncoder(t *testing.T, script string) *Role {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in encoder is a shell script")
	}
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	ladder := testLadder
	return &Role{env: &broadcast.Env{Config: broadcast.Config{Transcode: broadcast.TranscodeConfig{Runtime: "local", FFmpeg: path, GPU: "off"}}},
		ladder: &ladder, device: -1, metrics: newEncoderMetrics(&ladder)}
}

func TestEncoderErrorsCountFailedEncoders(t *testing.T) {
	plan := inputPlan{format: "mpegts", hasVideo: true}
	failing := scriptedEncoder(t, "cat >/dev/null\nexit 1\n")
	if err := failing.encode(context.Background(), strings.NewReader("source"), plan); err == nil {
		t.Fatal("a failing encoder ended without an error")
	}
	if got := failing.metrics.errors.Load(); got != 1 {
		t.Fatalf("encoder_errors %d after a failed encoder, want 1", got)
	}
	clean := scriptedEncoder(t, "exec cat >/dev/null\n")
	_ = clean.encode(context.Background(), strings.NewReader("source"), plan)
	if got := clean.metrics.errors.Load(); got != 0 {
		t.Fatalf("encoder_errors %d after an encoder that exited cleanly, want 0", got)
	}
	stopped := scriptedEncoder(t, "exec cat >/dev/null\n")
	ctx, cancel := context.WithCancel(context.Background())
	input, writer := io.Pipe()
	defer writer.Close()
	time.AfterFunc(200*time.Millisecond, cancel)
	_ = stopped.encode(ctx, input, plan)
	if got := stopped.metrics.errors.Load(); got != 0 {
		t.Fatalf("encoder_errors %d after the node stopped its encoder, want 0", got)
	}
	missing := scriptedEncoder(t, "")
	missing.env.Config.Transcode.FFmpeg = filepath.Join(t.TempDir(), "no-ffmpeg")
	if err := missing.encode(context.Background(), strings.NewReader("source"), plan); err == nil {
		t.Fatal("an encoder that cannot start ended without an error")
	}
	if got := missing.metrics.errors.Load(); got != 1 {
		t.Fatalf("encoder_errors %d after an encoder that could not start, want 1", got)
	}

	metrics := newEncoderMetrics(&testLadder)
	metrics.exited(context.Background(), nil)
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	metrics.exited(cancelled, errors.New("signal: killed"))
	metrics.failed()
	metrics.failed()
	var load mc.NodeLoad
	metrics.fill(time.Now(), &load)
	if load.EncoderErrors == nil || *load.EncoderErrors != 2 {
		t.Fatalf("encoder_errors %v, want 2 restarts", load.EncoderErrors)
	}
	if err := contracts.ValidateMediaNodeLoad(load); err != nil {
		t.Fatalf("the metrics refused: %v", err)
	}
}
