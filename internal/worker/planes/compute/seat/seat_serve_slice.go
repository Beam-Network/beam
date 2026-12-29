package seat

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strings"
	"time"

	"github.com/Beam-Network/beam/internal/modelserve"
	computehost "github.com/Beam-Network/beam/internal/worker/planes/compute/host"
	"github.com/Beam-Network/beam/internal/workload/contracts/runcontrol"
	"github.com/Beam-Network/beam/internal/workload/contracts/runseat"
)

func sliceSeat(seat runseat.Seat) bool {
	return seat.Serve != nil && seat.Serve.Shard != nil && lanesSeat(seat)
}

func (s *seatServe) startSlice(ctx context.Context) *seatFailure {
	host := s.host
	request, failure := s.sliceStart()
	if failure != nil {
		s.close()
		return failure
	}
	s.slice = &request
	lanes, applied, failure := host.attachLanes(ctx, s.fail)
	if failure != nil {
		s.close()
		return failure
	}

	lanes.byPeriod = true
	s.lanes = lanes
	go lanes.watch(s.ctx)
	go lanes.periods(s.ctx)
	protocol := runcontrol.MemberRunProtocol
	host.markReady(ctx, &protocol)
	shard := s.serve.Shard
	log.Printf("run seat %s: slice %d [%d, %d) of %s@%s ready on its seat socket, %s; its program starts with the seat's directory",
		host.seat.SeatID, shard.Shard, shard.Range[0], shard.Range[1], s.serve.Model.Repo, s.serve.Model.Revision, sliceKVBudget(shard))
	if applied {
		s.loadSlice()
	}
	return nil
}

func sliceKVBudget(shard *runcontrol.OfferShard) string {
	if budget := modelserve.KVBudgetMiB(shard.KVBytes); budget > 0 {
		return fmt.Sprintf("KV budget %d MiB (kv_bytes %d)", budget, shard.KVBytes)
	}
	return "KV budget the program's default (no kv_bytes)"
}

func (s *seatServe) sliceStart() (modelserve.StartRequest, *seatFailure) {
	digest, _ := computehost.NormalizedSHA256(s.host.seat.Slots[0].ArtifactSHA256)
	archive, err := s.fetchProgram(context.Background(), modelserve.Program{ArtifactSHA256: digest})
	if err != nil {
		return modelserve.StartRequest{}, failf("artifact_unavailable", true, "the slot's archive: %v", err)
	}
	predict, err := archivePredict(archive)
	if err != nil {
		return modelserve.StartRequest{}, failf("artifact_digest_mismatch", false, "%v", err)
	}
	canonical, err := runcontrol.JCS(predict)
	if err != nil {
		return modelserve.StartRequest{}, failf("artifact_digest_mismatch", false, "catalog.predict is not JSON: %v", err)
	}
	if sum := sha256.Sum256(canonical); hex.EncodeToString(sum[:]) != s.serve.PredictSHA256 {
		return modelserve.StartRequest{}, failf("artifact_digest_mismatch", false, "the program's catalog.predict is not the one the offer pins (predict_sha256)")
	}
	manifest, err := modelserve.ParseManifest(predict)
	if err != nil {
		return modelserve.StartRequest{}, failf("sandbox_failed", false, "the predict manifest: %v", err)
	}
	request, err := s.startRequest(sliceServiceID(s.host.seat.AttemptID), manifest)
	if err != nil {
		return modelserve.StartRequest{}, failf("sandbox_failed", false, "%v", err)
	}
	return request, nil
}

func sliceServiceID(attemptID string) string {
	sum := sha256.Sum256([]byte(attemptID))
	return "msvc_" + hex.EncodeToString(sum[:8])
}

func (s *seatServe) loadSlice() {
	s.mu.Lock()
	if s.serviceID != "" || s.closing {
		s.mu.Unlock()
		return
	}
	s.serviceID = s.slice.ServiceID
	s.mu.Unlock()
	ctx := s.ctx
	seatID := s.host.seat.SeatID
	go func() {
		result, err := s.manager.Start(ctx, *s.slice, modelserve.Authorization{Serve: true}, func(progress map[string]any) {
			log.Printf("run seat %s: slice program %v: %v", seatID, progress["phase"], progress["message"])
		})
		if err != nil {
			s.fail(ctx, sliceLoadFailure(err))
			return
		}
		log.Printf("run seat %s: slice program ready (%v)", seatID, result["operations"])
		s.watchSlice(ctx)
	}()
}

func sliceLoadFailure(err error) *seatFailure {
	coded := &modelserve.Error{Code: modelserve.CodeProgramFailed, Message: err.Error(), Retryable: true}
	_ = errors.As(err, &coded)
	switch coded.Code {
	case modelserve.CodeRuntimeUnavailable, modelserve.CodeCapacity:
		return failf("sandbox_failed", coded.Retryable, "the slice program did not start: %s", coded.Message)
	}
	return failf("action_exit_nonzero", coded.Retryable, "the slice program did not load (%s): %s", coded.Code, coded.Message)
}

func (s *seatServe) watchSlice(ctx context.Context) {
	ticker := time.NewTicker(laneWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if state, detail := serviceState(s.manager.Status(s.slice.ServiceID), s.slice.ServiceID); state != "ready" {
			s.fail(ctx, failf("action_exit_nonzero", false, "the slice program ended (%s): %s", state, detail))
			return
		}
	}
}

func serviceState(status map[string]any, serviceID string) (string, string) {
	services, _ := status["services"].([]map[string]any)
	for _, service := range services {
		if service["serviceId"] != serviceID {
			continue
		}
		state, _ := service["state"].(string)
		detail := ""
		if failure, ok := service["error"].(map[string]any); ok {
			detail = fmt.Sprint(failure["message"])
		}
		return state, detail
	}
	return "missing", ""
}

func (s *seatServe) fail(ctx context.Context, failure *seatFailure) {
	s.mu.Lock()
	if s.closing || s.failed {
		s.mu.Unlock()
		return
	}
	s.failed = true
	s.mu.Unlock()
	log.Printf("run seat %s: %s", s.host.seat.SeatID, failure.Error())
	s.host.emit(ctx, runseat.Event{Kind: runseat.EventLeft, Left: &runseat.Left{Reason: "failed", Failure: failure.failure()}}, false)
	go s.finish(failure)
}

func archivePredict(archive []byte) (json.RawMessage, error) {
	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("the program's archive is not gzip: %w", err)
	}
	reader := tar.NewReader(compressed)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the program's archive has no beam-action.json")
		}
		if err != nil {
			return nil, fmt.Errorf("read the program's archive: %w", err)
		}
		name := strings.TrimPrefix(path.Clean(header.Name), "./")
		if header.Typeflag != tar.TypeReg || path.Base(name) != "beam-action.json" || strings.Count(name, "/") > 1 {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(reader, maxServeRequestBytes+1))
		if err != nil || len(data) > maxServeRequestBytes {
			return nil, errors.New("the program's beam-action.json cannot be read within its bound")
		}
		var action struct {
			Catalog struct {
				Predict json.RawMessage `json:"predict"`
			} `json:"catalog"`
		}
		if err := json.Unmarshal(data, &action); err != nil {
			return nil, fmt.Errorf("the program's beam-action.json: %w", err)
		}
		if len(action.Catalog.Predict) == 0 || string(action.Catalog.Predict) == "null" {
			return nil, errors.New("the program declares no catalog.predict")
		}
		return action.Catalog.Predict, nil
	}
}
