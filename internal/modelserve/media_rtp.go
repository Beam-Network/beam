package modelserve

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	CodecVP8  = "video/VP8"
	CodecH264 = "video/H264"
)

var MediaCodecs = []string{CodecVP8, CodecH264}

var MediaOutputCodecs = []string{CodecVP8, CodecH264}

const (
	MaxMediaFrameBytes = 16 << 20

	mediaLineOverhead = 1 << 10

	mediaRTPPayloadBytes = 1100

	mediaClockRate = 90000
)

func CanonicalCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "video/vp8", "vp8":
		return CodecVP8
	case "video/h264", "h264":
		return CodecH264
	}
	return ""
}

type mediaFrame struct {
	timestamp uint32
	key       bool
	data      []byte
	arrived   time.Time
}

type frameAssembler struct {
	codec   string
	vp8     codecs.VP8Packet
	h264    codecs.H264Packet
	buf     []byte
	ts      uint32
	next    uint16
	started bool
	broken  bool

	startBroken bool
	waitKey     bool

	haveSeq bool

	dropped int64

	keyNeeded bool

	sps, pps []byte
}

func newFrameAssembler(codec string) (*frameAssembler, error) {
	codec = CanonicalCodec(codec)
	if codec == "" {
		return nil, errors.New("not a VP8 or H.264 track")
	}
	return &frameAssembler{codec: codec, waitKey: true}, nil
}

func (a *frameAssembler) push(packet *rtp.Packet, now time.Time) *mediaFrame {
	lost := a.haveSeq && packet.SequenceNumber != a.next
	if lost {

		if a.started {
			a.broken = true
		} else {
			a.startBroken = true
		}
	}
	a.haveSeq, a.next = true, packet.SequenceNumber+1
	if len(packet.Payload) == 0 {

		return nil
	}
	if a.started && packet.Timestamp != a.ts {

		a.reset(true)
		a.startBroken = a.startBroken || lost
	}
	if !a.started {
		a.started, a.ts, a.buf = true, packet.Timestamp, a.buf[:0]
		a.broken, a.startBroken = a.startBroken, false
		if a.codec == CodecVP8 {
			var head codecs.VP8Packet
			if _, err := head.Unmarshal(packet.Payload); err != nil || head.S != 1 || head.PID != 0 {

				a.broken = true
			}
		}
	}
	if !a.broken {
		var payload []byte
		var err error
		if a.codec == CodecVP8 {
			payload, err = a.vp8.Unmarshal(packet.Payload)
		} else {
			payload, err = a.h264.Unmarshal(packet.Payload)
		}
		if err != nil {
			a.broken = true
		} else {
			a.buf = append(a.buf, payload...)
		}
		if len(a.buf) > MaxMediaFrameBytes {
			a.broken = true
		}
	}
	if !packet.Marker {
		return nil
	}
	data := append([]byte(nil), a.buf...)
	broken := a.broken || len(data) == 0
	a.reset(false)
	if broken {
		a.dropBroken()
		return nil
	}
	if a.codec == CodecH264 {
		data = a.withParameterSets(data)
	}
	key := isKeyframe(a.codec, data)
	if a.waitKey && !key {
		a.dropped++
		a.keyNeeded = true
		return nil
	}
	a.waitKey = false
	return &mediaFrame{timestamp: packet.Timestamp, key: key, data: data, arrived: now}
}

func (a *frameAssembler) withParameterSets(data []byte) []byte {
	idr, hasSPS, hasPPS := false, false, false
	for _, nal := range annexBUnits(data) {
		if len(nal) == 0 {
			continue
		}
		switch nal[0] & 0x1f {
		case 5:
			idr = true
		case 7:
			hasSPS = true
			a.sps = append(append(a.sps[:0], 0, 0, 0, 1), nal...)
		case 8:
			hasPPS = true
			a.pps = append(append(a.pps[:0], 0, 0, 0, 1), nal...)
		}
	}
	if !idr || (hasSPS && hasPPS) || a.sps == nil || a.pps == nil {
		return data
	}
	out := make([]byte, 0, len(a.sps)+len(a.pps)+len(data))
	if !hasSPS {
		out = append(out, a.sps...)
	}
	if !hasPPS {
		out = append(out, a.pps...)
	}
	return append(out, data...)
}

func (a *frameAssembler) reset(broken bool) {
	a.started, a.broken, a.buf = false, false, a.buf[:0]
	a.h264 = codecs.H264Packet{}
	if broken {
		a.dropBroken()
	}
}

func (a *frameAssembler) dropBroken() {
	a.dropped++
	a.waitKey, a.keyNeeded = true, true
}

func (a *frameAssembler) restart() {
	a.started, a.broken, a.startBroken, a.haveSeq, a.buf = false, false, false, false, a.buf[:0]
	a.sps, a.pps = nil, nil
	a.h264 = codecs.H264Packet{}
	a.waitKey, a.keyNeeded = true, true
}

func isKeyframe(codec string, data []byte) bool {
	if codec == CodecVP8 {
		return len(data) > 0 && data[0]&0x01 == 0
	}
	for _, nal := range annexBUnits(data) {
		if len(nal) > 0 {
			switch nal[0] & 0x1f {
			case 5, 7:
				return true
			}
		}
	}
	return false
}

func annexBUnits(data []byte) [][]byte {
	var units [][]byte
	for len(data) > 0 {
		start := bytes.Index(data, []byte{0, 0, 1})
		if start < 0 {
			break
		}
		data = data[start+3:]
		end := bytes.Index(data, []byte{0, 0, 1})
		if end < 0 {
			units = append(units, data)
			break
		}
		unit := data[:end]
		for len(unit) > 0 && unit[len(unit)-1] == 0 {
			unit = unit[:len(unit)-1]
		}
		units = append(units, unit)
		data = data[end:]
	}
	return units
}

func frameDimensions(codec string, data []byte) (width, height int, ok bool) {
	if codec == CodecVP8 {
		if len(data) >= 10 && data[0]&1 == 0 && data[3] == 0x9d && data[4] == 0x01 && data[5] == 0x2a {
			return int(data[6]) | int(data[7]&0x3f)<<8, int(data[8]) | int(data[9]&0x3f)<<8, true
		}
		return 0, 0, false
	}
	for _, nal := range annexBUnits(data) {
		if len(nal) > 1 && nal[0]&0x1f == 7 {
			if width, height, err := parseH264SPS(nal); err == nil {
				return width, height, true
			}
		}
	}
	return 0, 0, false
}

func checkEncodedFrame(codec string, data []byte) error {
	if len(data) == 0 {
		return errors.New("an empty frame")
	}
	if codec == CodecVP8 {
		if len(data) < 3 {
			return errors.New("not a VP8 frame")
		}
		if data[0]&1 == 0 && (len(data) < 10 || data[3] != 0x9d || data[4] != 0x01 || data[5] != 0x2a) {
			return errors.New("a VP8 key frame without its start code")
		}
		return nil
	}
	if !bytes.HasPrefix(data, []byte{0, 0, 1}) && !bytes.HasPrefix(data, []byte{0, 0, 0, 1}) {
		return errors.New("not an Annex B H.264 access unit")
	}
	for _, nal := range annexBUnits(data) {
		if len(nal) > 0 && nal[0]&0x80 == 0 {
			if kind := nal[0] & 0x1f; kind >= 1 && kind <= 5 {
				return nil
			}
		}
	}
	return errors.New("an H.264 access unit without a slice")
}

func parseH264SPS(nal []byte) (int, int, error) {

	rbsp := make([]byte, 0, len(nal))
	zeros := 0
	for _, b := range nal[1:] {
		if zeros >= 2 && b == 3 {
			zeros = 0
			continue
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
		rbsp = append(rbsp, b)
	}
	r := &bitReader{data: rbsp}
	profile := r.bits(8)
	r.bits(16)
	r.ue()
	chroma := uint(1)
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		chroma = r.ue()
		if chroma == 3 {
			r.bits(1)
		}
		r.ue()
		r.ue()
		r.bits(1)
		if r.bits(1) == 1 {
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for list := 0; list < lists; list++ {
				if r.bits(1) == 1 {
					size := 16
					if list >= 6 {
						size = 64
					}
					last, next := 8, 8
					for index := 0; index < size; index++ {
						if next != 0 {
							next = (last + r.se() + 256) % 256
						}
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
	}
	r.ue()
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.bits(1)
		r.se()
		r.se()
		cycle := r.ue()
		if cycle > 255 {
			return 0, 0, errors.New("invalid SPS")
		}
		for index := uint(0); index < cycle; index++ {
			r.se()
		}
	}
	r.ue()
	r.bits(1)
	widthMBs := r.ue() + 1
	heightMapUnits := r.ue() + 1
	frameMBsOnly := r.bits(1)
	if frameMBsOnly == 0 {
		r.bits(1)
	}
	r.bits(1)
	width := int(widthMBs) * 16
	height := int(2-frameMBsOnly) * int(heightMapUnits) * 16
	if r.bits(1) == 1 {
		left, right, top, bottom := r.ue(), r.ue(), r.ue(), r.ue()
		unitX, unitY := 1, int(2-frameMBsOnly)
		switch chroma {
		case 1:
			unitX, unitY = 2, 2*int(2-frameMBsOnly)
		case 2:
			unitX, unitY = 2, int(2-frameMBsOnly)
		}
		width -= unitX * int(left+right)
		height -= unitY * int(top+bottom)
	}
	if r.failed || width <= 0 || height <= 0 || width > 16384 || height > 16384 {
		return 0, 0, errors.New("invalid SPS")
	}
	return width, height, nil
}

type bitReader struct {
	data   []byte
	pos    int
	failed bool
}

func (r *bitReader) bits(n int) uint {
	var value uint
	for index := 0; index < n; index++ {
		if r.pos >= len(r.data)*8 {
			r.failed = true
			return 0
		}
		bit := (r.data[r.pos/8] >> (7 - uint(r.pos%8))) & 1
		value = value<<1 | uint(bit)
		r.pos++
	}
	return value
}

func (r *bitReader) ue() uint {
	zeros := 0
	for r.bits(1) == 0 {
		if r.failed || zeros > 31 {
			r.failed = true
			return 0
		}
		zeros++
	}
	return (1<<zeros - 1) + r.bits(zeros)
}

func (r *bitReader) se() int {
	value := r.ue()
	if value%2 == 1 {
		return int((value + 1) / 2)
	}
	return -int(value / 2)
}

type framePacketizer struct {
	inner rtp.Packetizer
	last  uint32
	any   bool
}

func newFramePacketizer(codec string) (*framePacketizer, error) {
	var payloader rtp.Payloader
	switch CanonicalCodec(codec) {
	case CodecVP8:
		payloader = &codecs.VP8Payloader{}
	case CodecH264:
		payloader = &codecs.H264Payloader{}
	default:
		return nil, fmt.Errorf("unsupported video codec %s", codec)
	}
	return &framePacketizer{inner: rtp.NewPacketizer(mediaRTPPayloadBytes, 96, 0, payloader, rtp.NewRandomSequencer(), mediaClockRate)}, nil
}

func (p *framePacketizer) packetize(data []byte, timestamp uint32) []*rtp.Packet {
	if p.any && int32(timestamp-p.last) <= 0 {
		timestamp = p.last + mediaClockRate/30
	}
	p.last, p.any = timestamp, true
	packets := p.inner.Packetize(data, 0)
	for _, packet := range packets {
		packet.Timestamp = timestamp
	}
	return packets
}

type frameCarrier struct {
	root *os.Root

	owner *ContainerUser
}

func openFrameCarrier(dir string) (frameCarrier, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return frameCarrier{}, err
	}
	return frameCarrier{root: root}, nil
}

func (c frameCarrier) close() {
	if c.root != nil {
		_ = c.root.Close()
	}
}

func (c frameCarrier) put(name string, data []byte) (inline, path string, err error) {
	if len(data) > MaxMediaFrameBytes {
		return "", "", fmt.Errorf("an encoded frame of %d bytes, over %d", len(data), MaxMediaFrameBytes)
	}
	if base64.StdEncoding.EncodedLen(len(data))+mediaLineOverhead <= MaxProgramLineBytes {
		return base64.StdEncoding.EncodeToString(data), "", nil
	}
	if c.root == nil {
		return "", "", errors.New("no frames folder")
	}

	tmp := name + ".tmp"
	_ = c.root.Remove(tmp)
	file, err := c.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", err
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = c.root.Remove(tmp)
		return "", "", err
	}
	if c.owner != nil {
		uid, gid := c.owner.fileOwner()
		if err := c.root.Lchown(tmp, uid, gid); err != nil {
			_ = c.root.Remove(tmp)
			return "", "", err
		}
	}
	if err := c.root.Rename(tmp, name); err != nil {
		_ = c.root.Remove(tmp)
		return "", "", err
	}
	return "", name, nil
}

func (c frameCarrier) take(inline, name string) ([]byte, error) {
	if inline != "" {
		data, err := base64.StdEncoding.DecodeString(inline)
		if err != nil {
			return nil, errors.New("the frame's data is not base64")
		}
		if len(data) > MaxMediaFrameBytes {
			return nil, fmt.Errorf("an encoded frame of %d bytes, over %d", len(data), MaxMediaFrameBytes)
		}
		return data, nil
	}
	if !mediaFrameName(name) {
		return nil, fmt.Errorf("the frame's path %q is not a file name of the frames folder", name)
	}
	if c.root == nil {
		return nil, errors.New("no frames folder")
	}
	defer func() { _ = c.root.Remove(name) }()
	info, err := c.root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("the frame's file %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the frame's file %s is not a regular file", name)
	}

	file, err := c.root.OpenFile(name, os.O_RDONLY|frameOpenNonBlock, 0)
	if err != nil {
		return nil, fmt.Errorf("the frame's file %s: %w", name, err)
	}
	defer file.Close()
	if info, err = file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the frame's file %s is not a regular file", name)
	}
	if info.Size() > MaxMediaFrameBytes {
		return nil, fmt.Errorf("an encoded frame of %d bytes, over %d", info.Size(), MaxMediaFrameBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxMediaFrameBytes+1))
	if err != nil {
		return nil, fmt.Errorf("the frame's file %s: %w", name, err)
	}
	if len(data) > MaxMediaFrameBytes {
		return nil, fmt.Errorf("an encoded frame over %d bytes", MaxMediaFrameBytes)
	}
	return data, nil
}

func mediaFrameName(name string) bool {
	return safeRelativePathWithin(name, 255) && !strings.Contains(name, "/")
}
