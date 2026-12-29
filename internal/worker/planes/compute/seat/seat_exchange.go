package seat

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/beamlink/circuit"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

const (
	exchangeOperation = "op"
	exchangeRun       = "run_id"
	exchangeAttempt   = "attempt_id"
	exchangeFromSeat  = "from_seat"
	exchangeSHA256    = "sha256"
	exchangeSize      = "size_bytes"
)

func (s *seatHost) fetchArtifact(ctx context.Context, ref runcontrol.ArtifactRef, peers []runseat.Peer, deadline time.Time) (string, *seatFailure) {
	digest, err := computehost.NormalizedSHA256(ref.SHA256)
	if err != nil || ref.SizeBytes < 0 || ref.SizeBytes > runcontrol.MaxArtifactBytes {
		return "", failf("artifact_unavailable", false, "invalid artifact ref %q", ref.SHA256)
	}
	if ref.Location.Kind == runcontrol.LocationAgentHeld {

		return "", failf("artifact_unavailable", false, "artifact %s is held by agent seat %s: a Worker seat never reads an agent-held copy", digest, ref.Location.SeatID)
	}
	path := filepath.Join(s.workspace, runseat.ArtifactPath(digest))
	if info, statErr := os.Stat(path); statErr == nil {

		if info.Size() != ref.SizeBytes {
			return "", failf("artifact_digest_mismatch", true, "artifact %s holds %d bytes, not %d", digest, info.Size(), ref.SizeBytes)
		}
		return path, nil
	}
	location := ref.Location
	delivered := path
	if location.Kind == "seat-workspace" && strings.EqualFold(location.Hotkey, s.seat.Hotkey) {
		if location.AttemptID == s.seat.AttemptID {

			if delivered, err = computehost.SafeJoin(s.workspace, location.Path); err != nil {
				return "", failf("artifact_unavailable", false, "artifact %s: %v", digest, err)
			}
			return s.awaitDelivery(ctx, delivered, digest, ref.SizeBytes, deadline)
		}
		if source := s.exchange.local(location.AttemptID); source != nil {

			return s.copyFrom(source, digest, ref.SizeBytes)
		}
		peer, ok := findPeer(append(append([]runseat.Peer(nil), peers...), s.seat.Peers...), func(peer runseat.Peer) bool {
			return peer.AttemptID == location.AttemptID
		})
		if !ok {
			return "", failf("input_unavailable", true, "seat attempt %s is not a known peer", location.AttemptID)
		}
		return s.exchangeGet(ctx, peer, digest, ref.SizeBytes)
	}

	return s.awaitDelivery(ctx, delivered, digest, ref.SizeBytes, deadline)
}

func (s *seatHost) awaitDelivery(ctx context.Context, delivered, digest string, size int64, deadline time.Time) (string, *seatFailure) {
	path := filepath.Join(s.artifacts, digest)
	for {
		if info, statErr := os.Stat(path); delivered != path && statErr == nil && info.Size() == size {

			return path, nil
		}
		if info, statErr := os.Stat(delivered); statErr == nil && info.Mode().IsRegular() && info.Size() == size {
			if computehost.VerifyFileSHA256(delivered, digest) != nil {
				_ = os.Remove(delivered)
				return "", failf("artifact_digest_mismatch", true, "delivered artifact %s does not match its digest", digest)
			}
			if delivered == path {
				return path, nil
			}
			if _, _, err := s.storeArtifact(delivered, false); err != nil {
				return "", failf("input_unavailable", true, "keep delivered artifact %s: %v", digest, err)
			}
			return path, nil
		}
		if !time.Now().Before(deadline) {
			failure := failf("input_unavailable", true, "artifact %s was not delivered before the deadline", digest)
			failure.late = true
			return "", failure
		}
		select {
		case <-ctx.Done():
			return "", failf("input_unavailable", true, "artifact %s: %v", digest, ctx.Err())
		case <-time.After(computehost.SeatInboxInterval):
		}
	}
}

func (s *seatHost) stage(ctx context.Context, entry runcontrol.StagedArtifact, peers []runseat.Peer, deadline time.Time) *seatFailure {
	stored, failure := s.fetchArtifact(ctx, entry.Artifact, peers, deadline)
	if failure != nil {
		return failure
	}
	target, err := computehost.SafeJoin(s.workspace, entry.Path)
	if err != nil {
		return failf("input_unavailable", false, "stage %s: %v", entry.Path, err)
	}
	if target == stored {
		return nil
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode().IsRegular() && info.Size() == entry.Artifact.SizeBytes && computehost.VerifyFileSHA256(target, filepath.Base(stored)) == nil {
			return nil
		}
		if err := os.Remove(target); err != nil {
			return failf("input_unavailable", true, "stage %s: %v", entry.Path, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return failf("input_unavailable", true, "stage %s: %v", entry.Path, err)
	}
	if os.Link(stored, target) == nil {
		return nil
	}
	if err := computehost.CopyFile(stored, target); err != nil {
		return failf("input_unavailable", true, "stage %s: %v", entry.Path, err)
	}
	return nil
}

func findPeer(peers []runseat.Peer, match func(runseat.Peer) bool) (runseat.Peer, bool) {
	for _, peer := range peers {
		if match(peer) {
			return peer, true
		}
	}
	return runseat.Peer{}, false
}

func (s *seatHost) storeArtifact(source string, move bool) (string, int64, error) {
	file, err := os.Open(source)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, errors.New("artifact must be a regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", 0, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	target := filepath.Join(s.artifacts, digest)
	if _, err := os.Stat(target); err == nil {
		return digest, info.Size(), nil
	}
	if move && os.Rename(source, target) == nil {
		return digest, info.Size(), os.Chmod(target, 0o444)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	if _, failure := s.receive(file, digest, info.Size()); failure != nil {
		return "", 0, failure
	}
	return digest, info.Size(), nil
}

func (s *seatHost) receive(reader io.Reader, digest string, size int64) (string, *seatFailure) {
	temporary, err := os.CreateTemp(s.artifacts, ".receive-*")
	if err != nil {
		return "", failf("input_unavailable", true, "%v", err)
	}
	defer os.Remove(temporary.Name())
	hash := sha256.New()
	written, err := io.CopyN(io.MultiWriter(temporary, hash), reader, size)
	closeErr := temporary.Close()
	if err != nil || closeErr != nil {
		return "", failf("input_unavailable", true, "artifact %s: %d of %d bytes received: %v", digest, written, size, errors.Join(err, closeErr))
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return "", failf("artifact_digest_mismatch", true, "received artifact does not match %s", digest)
	}

	if err := os.Chmod(temporary.Name(), 0o444); err != nil {
		return "", failf("input_unavailable", true, "%v", err)
	}
	target := filepath.Join(s.artifacts, digest)
	if err := os.Rename(temporary.Name(), target); err != nil {
		return "", failf("input_unavailable", true, "%v", err)
	}
	return target, nil
}

func (s *seatHost) deliver(ctx context.Context, outputs map[heldOutput]runcontrol.ArtifactDigest, deliveries []runcontrol.OutputDeliveries, peers []runseat.Peer) error {
	known := append(append([]runseat.Peer(nil), peers...), s.seat.Peers...)
	for _, output := range deliveries {
		artifact, produced := outputs[heldKey(output.Port, output.Shard)]
		if !produced {
			continue
		}
		for _, delivery := range output.Deliveries {
			if delivery.Transport != runcontrol.TransportExchange {
				continue
			}
			for _, recipient := range delivery.To {
				peer, ok := findPeer(known, func(peer runseat.Peer) bool { return peer.SeatID == recipient.SeatID })
				if !ok {
					return fmt.Errorf("recipient seat %s is not a known peer", recipient.SeatID)
				}
				if reader := s.exchange.local(peer.AttemptID); reader != nil {

					if _, failure := reader.copyFrom(s, artifact.SHA256, artifact.SizeBytes); failure != nil {
						log.Printf("run seat %s: hand %s to seat %s of this Worker failed (the reader pulls it): %v", s.seat.SeatID, output.Port, recipient.SeatID, failure)
					}
					continue
				}
				if err := s.exchangePut(ctx, peer, filepath.Join(s.artifacts, artifact.SHA256), artifact.SHA256, artifact.SizeBytes); err != nil {
					if ctx.Err() != nil {
						return fmt.Errorf("push %s to seat %s: %w", output.Port, recipient.SeatID, err)
					}
					log.Printf("run seat %s: push %s to seat %s failed (the reader pulls it): %v", s.seat.SeatID, output.Port, recipient.SeatID, err)
				}
			}
		}
	}
	return nil
}

type heldOutput struct {
	port  string
	shard int64
}

func heldKey(port string, shard *int64) heldOutput {
	if shard == nil {
		return heldOutput{port: port, shard: -1}
	}
	return heldOutput{port: port, shard: *shard}
}

func (s *seatHost) serveExchangeStream(ctx context.Context, connection *circuit.Conn) {
	defer connection.Close()
	defer context.AfterFunc(ctx, func() { _ = connection.Close() })()
	metadata := connection.Metadata
	digest, err := computehost.NormalizedSHA256(metadata[exchangeSHA256])
	if err != nil || metadata[exchangeAttempt] != s.seat.AttemptID {
		_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: "unknown seat attempt or artifact"})
		return
	}
	switch metadata[exchangeOperation] {
	case runseat.ExchangeGet:
		file, err := os.Open(filepath.Join(s.artifacts, digest))
		if err != nil {
			_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: "artifact not held by this seat"})
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: "artifact not readable"})
			return
		}
		if writeExchangeHeader(connection, runseat.ExchangeHeader{OK: true, SizeBytes: info.Size()}) != nil {
			return
		}
		if _, err := io.CopyN(connection, file, info.Size()); err != nil {
			log.Printf("run seat %s: exchange get %s: %v", s.seat.SeatID, digest, err)
		}
	case runseat.ExchangePut:
		size, err := strconv.ParseInt(metadata[exchangeSize], 10, 64)
		if err != nil || size < 0 || size > runcontrol.MaxArtifactBytes {
			_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: "invalid artifact size"})
			return
		}
		started := time.Now()
		if _, failure := s.receive(connection, digest, size); failure != nil {
			_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: failure.Error()})
			return
		}
		s.receipt(metadata[exchangeFromSeat], digest, size, started)
		_ = writeExchangeHeader(connection, runseat.ExchangeHeader{OK: true, SizeBytes: size})
	default:
		_ = writeExchangeHeader(connection, runseat.ExchangeHeader{Error: "unknown exchange operation"})
	}
}

func (s *seatHost) exchangeGet(ctx context.Context, peer runseat.Peer, digest string, size int64) (string, *seatFailure) {
	connection, err := s.dialExchange(ctx, peer, map[string]string{exchangeOperation: runseat.ExchangeGet, exchangeSHA256: digest})
	if err != nil {
		return "", failf("input_unavailable", true, "pull %s from seat %s: %v", digest, peer.SeatID, err)
	}
	defer connection.Close()
	defer context.AfterFunc(ctx, func() { _ = connection.Close() })()
	reader := bufio.NewReader(connection)
	header, err := readExchangeHeader(reader)
	if err != nil {
		return "", failf("input_unavailable", true, "pull %s from seat %s: %v", digest, peer.SeatID, err)
	}
	if !header.OK {
		return "", failf("input_unavailable", true, "pull %s from seat %s: %s", digest, peer.SeatID, header.Error)
	}
	if header.SizeBytes != size {
		return "", failf("artifact_digest_mismatch", true, "seat %s holds %d bytes of %s, not %d", peer.SeatID, header.SizeBytes, digest, size)
	}
	started := time.Now()
	stored, failure := s.receive(reader, digest, size)
	if failure == nil {
		s.receipt(peer.SeatID, digest, size, started)
	}
	return stored, failure
}

func (s *seatHost) receipt(fromSeat, digest string, size int64, started time.Time) {
	s.mu.Lock()
	s.receipts = append(s.receipts, runseat.Receipt{FromSeat: fromSeat, ToSeat: s.seat.SeatID, SHA256: digest, SizeBytes: size,
		DurationMS: time.Since(started).Milliseconds()})
	s.mu.Unlock()
}

func (s *seatHost) flushReceipts(ctx context.Context) {
	for {
		s.mu.Lock()
		count := min(len(s.receipts), runseat.MaxReceiptsByEvent)
		batch := append([]runseat.Receipt(nil), s.receipts[:count]...)
		s.receipts = s.receipts[count:]
		s.mu.Unlock()
		if count == 0 {
			return
		}
		s.emit(ctx, runseat.Event{Kind: runseat.EventReceipts, Receipts: batch}, false)
	}
}

func (s *seatHost) exchangePut(ctx context.Context, peer runseat.Peer, path, digest string, size int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	connection, err := s.dialExchange(ctx, peer, map[string]string{exchangeOperation: runseat.ExchangePut,
		exchangeSHA256: digest, exchangeSize: strconv.FormatInt(size, 10)})
	if err != nil {
		return err
	}
	defer connection.Close()
	defer context.AfterFunc(ctx, func() { _ = connection.Close() })()
	if _, err := io.CopyN(connection, file, size); err != nil {
		return err
	}
	header, err := readExchangeHeader(bufio.NewReader(connection))
	if err != nil {
		return err
	}
	if !header.OK {
		return errors.New(header.Error)
	}
	return nil
}

func (s *seatHost) dialExchange(ctx context.Context, peer runseat.Peer, metadata map[string]string) (*circuit.Conn, error) {
	if s.transport == nil || s.seat.ExchangeCircuitID == "" {
		return nil, errors.New("this seat has no exchange circuit")
	}
	if peer.NodeID == "" {
		return nil, fmt.Errorf("seat %s has no node", peer.SeatID)
	}
	metadata[exchangeRun] = s.seat.RunID
	metadata[exchangeAttempt] = peer.AttemptID
	metadata[exchangeFromSeat] = s.seat.SeatID
	return s.transport.Dial(ctx, s.seat.ExchangeCircuitID, peer.NodeID,
		circuit.OpenRequest{Protocol: runseat.ExchangeProtocol, Metadata: metadata})
}

func writeExchangeHeader(writer io.Writer, header runseat.ExchangeHeader) error {
	encoded, err := json.Marshal(header)
	if err != nil {
		return err
	}
	_, err = writer.Write(append(encoded, '\n'))
	return err
}

func readExchangeHeader(reader *bufio.Reader) (runseat.ExchangeHeader, error) {
	var header runseat.ExchangeHeader
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return header, fmt.Errorf("read exchange header: %w", err)
	}
	if err := json.Unmarshal(line, &header); err != nil {
		return header, errors.New("invalid exchange header")
	}
	return header, nil
}
