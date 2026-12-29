package runstream

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"strconv"
)

const (
	ChooseFixed = "fixed"

	ChooseHash = "hash"

	ChooseLeastLoaded = "least-loaded"

	ChooseWeighted = "weighted"

	ChooseFollow = "follow"

	ChoosePath = "path"

	ChooseProgram = "program"
)

var Choosers = []string{ChooseFixed, ChooseHash, ChooseLeastLoaded, ChooseWeighted, ChooseFollow, ChoosePath, ChooseProgram}

const RouteDomain = "beam.stream-route/v1"

type Chooser struct {
	Kind   string
	Sticky bool
	Lane   string
}

type Candidate struct {
	Seat string

	Free uint64

	Weight float64
}

func routeScore(lane string, key uint64, seat string) uint64 {
	sum := sha256.Sum256([]byte(RouteDomain + "\n" + lane + "\n" + strconv.FormatUint(key, 10) + "\n" + seat))
	return binary.BigEndian.Uint64(sum[:8])
}

func Pick(kind, lane string, key uint64, candidates []Candidate) string {
	if len(candidates) == 0 {
		return ""
	}
	switch kind {
	case ChooseFixed:
		return candidates[0].Seat
	case ChooseHash:
		best, bestScore := "", uint64(0)
		for _, candidate := range candidates {
			if score := routeScore(lane, key, candidate.Seat); best == "" || score > bestScore {
				best, bestScore = candidate.Seat, score
			}
		}
		return best
	case ChooseLeastLoaded:
		best, bestFree, bestScore := "", uint64(0), uint64(0)
		for _, candidate := range candidates {
			score := routeScore(lane, key, candidate.Seat)
			if best == "" || candidate.Free > bestFree || (candidate.Free == bestFree && score > bestScore) {
				best, bestFree, bestScore = candidate.Seat, candidate.Free, score
			}
		}
		return best
	case ChooseWeighted:
		best, bestValue := "", math.Inf(-1)
		for _, candidate := range candidates {
			weight := candidate.Weight
			if !(weight > 0) || math.IsInf(weight, 0) {
				weight = 1
			}

			u := float64(2*(routeScore(lane, key, candidate.Seat)>>12)+1) / (1 << 53)
			if value := -weight / math.Log(u); best == "" || value > bestValue {
				best, bestValue = candidate.Seat, value
			}
		}
		return best
	}
	return ""
}

type keyTable struct {
	limit int
	seats map[uint64]string
	order []uint64
}

const maxRouteKeys = 65_536

func newKeyTable(limit int) *keyTable {
	return &keyTable{limit: limit, seats: map[uint64]string{}}
}

func (t *keyTable) get(key uint64) (string, bool) {
	seat, found := t.seats[key]
	return seat, found
}

func (t *keyTable) set(key uint64, seat string) {
	if _, found := t.seats[key]; !found {
		t.order = append(t.order, key)
		for len(t.seats) >= t.limit && len(t.order) > 0 {
			oldest := t.order[0]
			t.order = t.order[1:]
			delete(t.seats, oldest)
		}
	}
	t.seats[key] = seat
}

func (t *keyTable) remove(key uint64) {
	if _, found := t.seats[key]; !found {
		return
	}
	delete(t.seats, key)
	for index, candidate := range t.order {
		if candidate == key {
			t.order = append(t.order[:index], t.order[index+1:]...)
			break
		}
	}
}

func (t *keyTable) keys() []uint64 {
	keys := make([]uint64, 0, len(t.seats))
	for _, key := range t.order {
		if _, found := t.seats[key]; found {
			keys = append(keys, key)
		}
	}
	return keys
}
