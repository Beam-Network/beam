package runstream

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

type Cause struct {
	LaneIdx uint8
	Seq     uint64
}

type FrameHeader struct {
	Seq    uint64
	Key    uint64
	Len    uint32
	Flags  uint16
	Causes []Cause
	Commit []byte
	Units  uint32
}

const (
	headerFixedBytes = 8 + 8 + 4 + 2 + 1 + 1 + 4
	causeBytes       = 9

	MaxHeaderBytes = headerFixedBytes + MaxCauses*causeBytes + MaxCommitBytes

	flagsOffset = 20
)

func (h FrameHeader) Size() int {
	return headerFixedBytes + len(h.Causes)*causeBytes + len(h.Commit)
}

func (h FrameHeader) Validate() Issues {
	var issues Issues
	add := func(path, message string) {
		issues = append(issues, Issue{Code: CodeInvalidValue, Path: path, Message: message})
	}
	if h.Seq < 1 || h.Seq > MaxSeq {
		add("seq", "a sequence number from 1 to 2^53 − 1")
	}
	if h.Len > MaxFrameBytes {
		add("len", fmt.Sprintf("at most %d bytes", MaxFrameBytes))
	}
	if h.Flags&^knownFlags != 0 {
		add("flags", "reserved flag bits are 0")
	}
	if len(h.Causes) > MaxCauses {
		add("causes", fmt.Sprintf("at most %d causes", MaxCauses))
	}
	for index, cause := range h.Causes {
		if cause.LaneIdx >= MaxLanes {
			add("causes."+strconv.Itoa(index)+".lane_idx", fmt.Sprintf("a lane index below %d", MaxLanes))
		}
		if cause.Seq < 1 || cause.Seq > MaxSeq {
			add("causes."+strconv.Itoa(index)+".seq", "a sequence number from 1 to 2^53 − 1")
		}
	}
	if len(h.Commit) > MaxCommitBytes {
		add("commit", fmt.Sprintf("at most %d bytes", MaxCommitBytes))
	}
	if h.Flags&FlagBytesMode != 0 && len(h.Commit) > 0 {
		add("commit", "a bytes-mode frame carries no commit")
	}
	return issues
}

func AppendHeader(dst []byte, h FrameHeader) ([]byte, error) {
	if issues := h.Validate(); len(issues) > 0 {
		return dst, issues
	}
	dst = binary.BigEndian.AppendUint64(dst, h.Seq)
	dst = binary.BigEndian.AppendUint64(dst, h.Key)
	dst = binary.BigEndian.AppendUint32(dst, h.Len)
	dst = binary.BigEndian.AppendUint16(dst, h.Flags)
	dst = append(dst, byte(len(h.Causes)))
	for _, cause := range h.Causes {
		dst = append(dst, cause.LaneIdx)
		dst = binary.BigEndian.AppendUint64(dst, cause.Seq)
	}
	dst = append(dst, byte(len(h.Commit)))
	dst = append(dst, h.Commit...)
	return binary.BigEndian.AppendUint32(dst, h.Units), nil
}

func DecodeHeader(data []byte) (FrameHeader, int, Issues) {
	truncated := Issues{{Code: CodeInvalidValue, Message: "truncated frame header"}}
	var h FrameHeader
	if len(data) < 8+8+4+2+1 {
		return h, 0, truncated
	}
	h.Seq = binary.BigEndian.Uint64(data[0:])
	h.Key = binary.BigEndian.Uint64(data[8:])
	h.Len = binary.BigEndian.Uint32(data[16:])
	h.Flags = binary.BigEndian.Uint16(data[20:])
	count := int(data[22])
	at := 23
	if len(data) < at+count*causeBytes+1 {
		return h, 0, truncated
	}
	if count > 0 {
		h.Causes = make([]Cause, count)
	}
	for index := range count {
		h.Causes[index] = Cause{LaneIdx: data[at], Seq: binary.BigEndian.Uint64(data[at+1:])}
		at += causeBytes
	}
	commitLength := int(data[at])
	at++
	if len(data) < at+commitLength+4 {
		return h, 0, truncated
	}
	if commitLength > 0 {
		h.Commit = append([]byte(nil), data[at:at+commitLength]...)
	}
	at += commitLength
	h.Units = binary.BigEndian.Uint32(data[at:])
	at += 4
	if issues := h.Validate(); len(issues) > 0 {
		return h, 0, issues
	}
	return h, at, nil
}

type FrameHeaderView struct {
	Seq   uint64 `json:"seq"`
	Key   string `json:"key"`
	Len   uint32 `json:"len"`
	Flags struct {
		Last       bool `json:"last"`
		Retransmit bool `json:"retransmit"`
		BytesMode  bool `json:"bytes_mode"`
	} `json:"flags"`
	Causes []CauseView `json:"causes"`
	Commit string      `json:"commit"`
	Units  uint32      `json:"units"`
}

type CauseView struct {
	LaneIdx uint8  `json:"lane_idx"`
	Seq     uint64 `json:"seq"`
}

func (h FrameHeader) View() FrameHeaderView {
	var view FrameHeaderView
	view.Seq = h.Seq
	view.Key = strconv.FormatUint(h.Key, 10)
	view.Len = h.Len
	view.Flags.Last = h.Flags&FlagLast != 0
	view.Flags.Retransmit = h.Flags&FlagRetransmit != 0
	view.Flags.BytesMode = h.Flags&FlagBytesMode != 0
	view.Causes = make([]CauseView, len(h.Causes))
	for index, cause := range h.Causes {
		view.Causes[index] = CauseView{LaneIdx: cause.LaneIdx, Seq: cause.Seq}
	}
	view.Commit = hex.EncodeToString(h.Commit)
	view.Units = h.Units
	return view
}

func (view FrameHeaderView) Header() (FrameHeader, error) {
	key, err := strconv.ParseUint(view.Key, 10, 64)
	if err != nil {
		return FrameHeader{}, err
	}
	commit, err := hex.DecodeString(view.Commit)
	if err != nil {
		return FrameHeader{}, err
	}
	h := FrameHeader{Seq: view.Seq, Key: key, Len: view.Len, Units: view.Units}
	if len(commit) > 0 {
		h.Commit = commit
	}
	if view.Flags.Last {
		h.Flags |= FlagLast
	}
	if view.Flags.Retransmit {
		h.Flags |= FlagRetransmit
	}
	if view.Flags.BytesMode {
		h.Flags |= FlagBytesMode
	}
	if len(view.Causes) > 0 {
		h.Causes = make([]Cause, len(view.Causes))
		for index, cause := range view.Causes {
			h.Causes[index] = Cause{LaneIdx: cause.LaneIdx, Seq: cause.Seq}
		}
	}
	return h, nil
}

func (h FrameHeader) MarshalJSON() ([]byte, error) { return json.Marshal(h.View()) }

const maxRecordBody = 16 + MaxHeaderBytes + MaxChunkBytes

var errRecord = errors.New("runstream: malformed record")

func writeRecord(w io.Writer, kind byte, parts ...[]byte) error {
	size := 0
	for _, part := range parts {
		size += len(part)
	}
	var tail []byte
	if count := len(parts); count > 0 && len(parts[count-1]) > 4096 {
		tail = parts[count-1]
		parts = parts[:count-1]
	}
	head := make([]byte, 5, 5+size-len(tail))
	head[0] = kind
	binary.BigEndian.PutUint32(head[1:], uint32(size))
	for _, part := range parts {
		head = append(head, part...)
	}
	if _, err := w.Write(head); err != nil {
		return err
	}
	if tail != nil {
		_, err := w.Write(tail)
		return err
	}
	return nil
}

func readRecord(r io.Reader, buffer []byte) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, buffer, err
	}
	size := binary.BigEndian.Uint32(head[1:])
	kind := head[0]
	bound := uint32(maxRecordBody)
	if kind == RecordControl {
		bound = MaxControlBytes
	}
	if kind < RecordControl || kind > RecordChunk || size > bound {
		return 0, buffer, fmt.Errorf("%w: kind %d, %d bytes", errRecord, kind, size)
	}
	if cap(buffer) < int(size) {
		buffer = make([]byte, size)
	}
	buffer = buffer[:size]
	if _, err := io.ReadFull(r, buffer); err != nil {
		return 0, buffer, err
	}
	return kind, buffer, nil
}
