package contracts

import (
	"errors"
	"math"
	"time"
)

const RoomSourceWindowChunks = 4

const roomBufferOverheadBytes = int64(32 << 20)

func RoomBufferMemoryBytes(fileSize, chunkSize int64) int64 {
	payload := min(fileSize, chunkSize)
	if payload <= 0 {
		return 0
	}
	chunks := min(int64(RoomSourceWindowChunks), (fileSize+payload-1)/payload)
	if payload > (math.MaxInt64-roomBufferOverheadBytes)/chunks {
		return 0
	}
	return chunks*payload + roomBufferOverheadBytes
}

func RoomSourceWindow(fileSize, chunkSize, reservedBytes int64) int64 {
	payload := min(fileSize, chunkSize)
	if payload <= 0 || reservedBytes < roomBufferOverheadBytes+payload {
		return 0
	}
	return min(int64(RoomSourceWindowChunks), (reservedBytes-roomBufferOverheadBytes)/payload)
}

func RoomStorageSourceMemoryBytes(fileSize, chunkSize int64) int64 {
	payload := min(fileSize, chunkSize)
	if payload <= 0 || payload > (math.MaxInt64-roomBufferOverheadBytes)/2 {
		return 0
	}
	return 2*payload + roomBufferOverheadBytes
}

type SourceReadEvidence struct {
	ChunkIndex   int64 `json:"chunk_index"`
	ReadCount    int64 `json:"read_count"`
	PayloadBytes int64 `json:"payload_bytes"`
	WireBytes    int64 `json:"wire_bytes"`
}

func (read SourceReadEvidence) Validate(fileSize, chunkSize, start, end int64, protection RoomTransferProtection) error {
	if read.ChunkIndex < start || read.ChunkIndex > end || read.ReadCount <= 0 {
		return errors.New("source read counters are outside the assignment")
	}
	_, length := ChunkRange(fileSize, chunkSize, read.ChunkIndex)
	wireLength := length
	if protection.Valid() {
		wireLength += 25
	}
	if length <= 0 || wireLength <= 0 || read.ReadCount > math.MaxInt64/wireLength ||
		read.PayloadBytes != length*read.ReadCount || read.WireBytes != wireLength*read.ReadCount {
		return errors.New("source read counters do not match the protected range")
	}
	return nil
}

type StorageLease struct {
	MemberID   string `json:"member_id"`
	ResourceID string `json:"resource_id"`
	SizeBytes  int64  `json:"size_bytes"`
	ETag       string `json:"etag,omitempty"`
	VersionID  string `json:"version_id,omitempty"`
}

func (storage StorageLease) Validate(role string) error {
	if storage.MemberID == "" || storage.ResourceID == "" || storage.SizeBytes <= 0 {
		return errors.New("storage lease identity is invalid")
	}
	if role == TunnelLeaseRoleSourceRead && storage.ETag == "" && storage.VersionID == "" {
		return errors.New("storage source must be frozen by provider identity")
	}
	return nil
}

type StorageRouteRequest struct {
	ContentMD5    string `json:"content_md5,omitempty"`
	SchemaVersion string `json:"schema_version"`
	LeaseID       string `json:"lease_id"`
	TransferID    string `json:"transfer_id"`
	LaneID        string `json:"lane_id"`
	Attempt       int64  `json:"attempt"`
	WorkerID      string `json:"worker_id"`
	ChunkIndex    int64  `json:"chunk_index"`
}

type StorageRoute struct {
	ChunkIndex int64        `json:"chunk_index"`
	Offset     int64        `json:"offset"`
	Length     int64        `json:"length"`
	ExpiresAt  time.Time    `json:"expires_at"`
	Endpoint   HTTPEndpoint `json:"endpoint"`
	PartNumber int64        `json:"part_number,omitempty"`
	UploadID   string       `json:"upload_id,omitempty"`
}

type StorageRangeResult struct {
	LeaseID     string    `json:"lease_id"`
	MemberID    string    `json:"member_id"`
	Role        string    `json:"role"`
	ChunkIndex  int64     `json:"chunk_index"`
	Offset      int64     `json:"offset"`
	Length      int64     `json:"length"`
	RangeSHA256 string    `json:"range_sha256"`
	ETag        string    `json:"etag,omitempty"`
	VersionID   string    `json:"version_id,omitempty"`
	PartNumber  int64     `json:"part_number,omitempty"`
	UploadID    string    `json:"upload_id,omitempty"`
	CompletedAt time.Time `json:"completed_at"`
}

func MultipartPartNumber(chunkIndex int64) int64 {
	if chunkIndex < 0 || chunkIndex >= 10000 {
		return 0
	}
	return chunkIndex + 1
}
