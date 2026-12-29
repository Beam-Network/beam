package transcode

import "testing"

const bigFrame = 600 << 10

func feedOf(t *testing.T) (*composer, *videoFeed, *videoSlot) {
	t.Helper()
	c, _ := testComposer(t)
	join(t, c, "p1", "Ada", 1)
	publish(t, c, camera("cam", "p1"))
	slot := layerSlot(c, "cam", 0)
	c.mu.Lock()
	feed := c.feeds["cam"]
	c.mu.Unlock()
	if slot == nil || feed == nil {
		t.Fatal("the published camera has no feed")
	}
	return c, feed, slot
}

func frameOf(at int64, key bool, size int) videoFrame {
	return videoFrame{at: at, key: key, codec: "vp8", data: make([]byte, size)}
}

func TestAFeedQueueHoldsAtMostItsBytes(t *testing.T) {
	c, feed, slot := feedOf(t)
	for i := range 20 {
		at := int64(i * 40)
		c.onVideoFrame(slot, frameOf(at, i == 0, bigFrame), at)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	want := videoQueueBytes / bigFrame
	if len(feed.queue) != want || feed.queueBytes != want*bigFrame {
		t.Fatalf("the queue holds %d frames, %d bytes; want %d frames within %d bytes", len(feed.queue), feed.queueBytes, want, videoQueueBytes)
	}
	if len(feed.gop) != 20-want || feed.gopBytes != (20-want)*bigFrame || !feed.gop[0].key {
		t.Fatalf("the open GOP holds %d frames, %d bytes, want the %d frames played from the queue", len(feed.gop), feed.gopBytes, 20-want)
	}
}

func TestAFeedQueueOfSmallFramesKeepsThemAll(t *testing.T) {
	c, feed, slot := feedOf(t)
	for i := range 250 {
		at := int64(i * 40)
		c.onVideoFrame(slot, frameOf(at, i == 0, 20<<10), at)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(feed.queue) != 250 || feed.queueBytes != 250*20<<10 || feed.gop != nil {
		t.Fatalf("the queue holds %d frames, %d bytes, GOP %d frames; want all 250 queued", len(feed.queue), feed.queueBytes, len(feed.gop))
	}
}

func TestAnOpenGOPPastItsBytesIsDropped(t *testing.T) {
	feed := &videoFeed{trackID: "cam"}
	fits := videoGOPBytes / bigFrame
	for i := range fits {
		feed.played(frameOf(int64(i*40), i == 0, bigFrame))
	}
	if len(feed.gop) != fits || feed.gopBytes != fits*bigFrame {
		t.Fatalf("the open GOP holds %d frames, %d bytes, want %d frames", len(feed.gop), feed.gopBytes, fits)
	}
	feed.played(frameOf(int64(fits*40), false, bigFrame))
	if feed.gop != nil || feed.gopBytes != 0 {
		t.Fatalf("the open GOP past %d bytes holds %d frames, %d bytes, want it dropped", videoGOPBytes, len(feed.gop), feed.gopBytes)
	}
	feed.played(frameOf(int64((fits+1)*40), false, bigFrame))
	if feed.gop != nil {
		t.Fatal("a dropped open GOP takes a frame before the next key frame")
	}
	feed.played(frameOf(int64((fits+2)*40), true, 1000))
	if len(feed.gop) != 1 || feed.gopBytes != 1000 {
		t.Fatalf("the next key frame starts an open GOP of %d frames, %d bytes, want one of 1000 bytes", len(feed.gop), feed.gopBytes)
	}
}

func TestAnOpenGOPAtItsRefreshBytesAsksForAKeyFrame(t *testing.T) {
	c, feed, slot := feedOf(t)
	below := (gopRefreshBytes - 1) / bigFrame
	var at int64
	push := func(n int) {
		for range n {
			c.onVideoFrame(slot, frameOf(at, at == 0, bigFrame), at)
			c.mu.Lock()
			feed.play(at)
			c.mu.Unlock()
			at += 40
		}
	}
	push(below)
	c.maintainVideo(at, nil)
	if slot.asked {
		t.Fatalf("a feed whose open GOP holds %d bytes asks for a key frame, want none below %d", feed.gopBytes, gopRefreshBytes)
	}
	push(1)
	c.maintainVideo(at, nil)
	if !slot.asked || feed.gopBytes < gopRefreshBytes || feed.gopBytes > videoGOPBytes {
		t.Fatalf("a feed whose open GOP holds %d bytes asked %v, want a key frame request from %d", feed.gopBytes, slot.asked, gopRefreshBytes)
	}
}
