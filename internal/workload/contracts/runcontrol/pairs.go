package runcontrol

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

const StreamPairHashDomain = "beam.stream-pair/v1"

type PairRule struct {
	All       bool      `json:"all,omitempty"`
	Hash      *HashRule `json:"hash,omitempty"`
	Reverse   string    `json:"reverse,omitempty"`
	Shard     string    `json:"shard,omitempty"`
	FromShard string    `json:"from_shard,omitempty"`
	Within    string    `json:"within,omitempty"`
}

type HashRule struct {
	Fanout int `json:"fanout"`
}

type LaneRule struct {
	From string   `json:"from"`
	To   string   `json:"to"`
	Pair PairRule `json:"pair"`
}

type LaneSeat struct {
	SeatID string            `json:"seat_id"`
	Role   string            `json:"role"`
	Shard  *int              `json:"shard"`
	Groups map[string]string `json:"groups"`
}

type LaneDirectory struct {
	Seats  []LaneSeat     `json:"seats"`
	Shards map[string]int `json:"shards"`
}

type LanePair struct {
	From string `json:"from"`
	To   string `json:"to"`
}

func LanePairs(directory LaneDirectory, lanes map[string]LaneRule, lane string) []LanePair {
	rule, found := lanes[lane]
	if !found {
		return nil
	}
	if rule.Pair.Reverse == "" {
		return directPairs(directory, rule, lane)
	}
	source, found := lanes[rule.Pair.Reverse]
	if !found || source.Pair.Reverse != "" {
		return nil
	}
	place := placeOf(directory)
	direct := directPairs(directory, source, rule.Pair.Reverse)
	pairs := make([]LanePair, len(direct))
	for index, pair := range direct {
		pairs[index] = LanePair{From: pair.To, To: pair.From}
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		if place[pairs[i].From] != place[pairs[j].From] {
			return place[pairs[i].From] < place[pairs[j].From]
		}
		return place[pairs[i].To] < place[pairs[j].To]
	})
	return pairs
}

type CollectiveRule struct {
	Group string `json:"group"`
	By    string `json:"by,omitempty"`
}

func CollectivePairs(directory LaneDirectory, collectives map[string]CollectiveRule, name string) []LanePair {
	rule, found := collectives[name]
	if !found {
		return nil
	}
	ringOf := func(seat LaneSeat) (string, bool) {
		instance, in := seat.Groups[rule.Group]
		if !in {
			return "", false
		}
		if rule.By != "shard" {
			return instance, true
		}
		if seat.Shard == nil {
			return "", false
		}
		return instance + "\n" + strconv.Itoa(*seat.Shard), true
	}
	rings := map[string][]string{}
	place := map[string]int{}
	for _, seat := range directory.Seats {
		if ring, in := ringOf(seat); in {
			place[seat.SeatID] = len(rings[ring])
			rings[ring] = append(rings[ring], seat.SeatID)
		}
	}
	var pairs []LanePair
	for _, seat := range directory.Seats {
		ring, in := ringOf(seat)
		if !in || len(rings[ring]) < 2 {
			continue
		}
		members := rings[ring]
		pairs = append(pairs, LanePair{From: seat.SeatID, To: members[(place[seat.SeatID]+1)%len(members)]})
	}
	return pairs
}

func LaneDegrees(directory LaneDirectory, lanes map[string]LaneRule) map[string]int {
	peers := map[string]map[string]bool{}
	for _, seat := range directory.Seats {
		peers[seat.SeatID] = map[string]bool{}
	}
	for lane := range lanes {
		for _, pair := range LanePairs(directory, lanes, lane) {
			if set := peers[pair.From]; set != nil {
				set[pair.To] = true
			}
			if set := peers[pair.To]; set != nil {
				set[pair.From] = true
			}
		}
	}
	degrees := make(map[string]int, len(peers))
	for seat, set := range peers {
		degrees[seat] = len(set)
	}
	return degrees
}

func placeOf(directory LaneDirectory) map[string]int {
	place := make(map[string]int, len(directory.Seats))
	for index, seat := range directory.Seats {
		place[seat.SeatID] = index
	}
	return place
}

func directPairs(directory LaneDirectory, rule LaneRule, lane string) []LanePair {
	pair := rule.Pair
	instanceOf := func(seat LaneSeat) (string, bool) {
		if pair.Within == "" {
			return "", true
		}
		instance, found := seat.Groups[pair.Within]
		return instance, found
	}
	fromShards, fromSharded := directory.Shards[rule.From]
	toShards, toSharded := directory.Shards[rule.To]
	keptSender := func(seat LaneSeat) bool {
		if pair.FromShard == "" {
			return true
		}
		if !fromSharded || seat.Shard == nil {
			return false
		}
		if pair.FromShard == "first" {
			return *seat.Shard == 0
		}
		return *seat.Shard == fromShards-1
	}
	var senders, receivers []LaneSeat
	for _, seat := range directory.Seats {
		if _, found := instanceOf(seat); !found {
			continue
		}
		if seat.Role == rule.From && keptSender(seat) {
			senders = append(senders, seat)
		}
		if seat.Role == rule.To {
			receivers = append(receivers, seat)
		}
	}
	instance := func(seat LaneSeat) string { value, _ := instanceOf(seat); return value }
	var pairs []LanePair
	switch {
	case pair.All:
		byInstance := bucket(receivers, instance)
		for _, sender := range senders {
			for _, receiver := range byInstance[instance(sender)] {
				if receiver.SeatID != sender.SeatID {
					pairs = append(pairs, LanePair{From: sender.SeatID, To: receiver.SeatID})
				}
			}
		}
	case pair.Shard != "":
		if !toSharded {
			return nil
		}
		var sharded []LaneSeat
		for _, receiver := range receivers {
			if receiver.Shard != nil {
				sharded = append(sharded, receiver)
			}
		}
		byShard := bucket(sharded, func(seat LaneSeat) string { return instance(seat) + "\n" + strconv.Itoa(*seat.Shard) })
		for _, sender := range senders {
			target, ok := targetShard(pair.Shard, sender.Shard, toShards)
			if !ok || target < 0 || target >= toShards {
				continue
			}
			for _, receiver := range byShard[instance(sender)+"\n"+strconv.Itoa(target)] {
				if receiver.SeatID != sender.SeatID {
					pairs = append(pairs, LanePair{From: sender.SeatID, To: receiver.SeatID})
				}
			}
		}
	case pair.Hash != nil:
		fanout := pair.Hash.Fanout
		place := placeOf(directory)
		sendersOf := bucket(senders, instance)
		type ring struct {
			keys  []string
			seats []LaneSeat
			cap   int
			held  map[string]int
		}
		rings := map[string]*ring{}
		receiversOf := bucket(receivers, instance)
		for _, name := range bucketOrder(receivers, instance) {
			members := receiversOf[name]
			type point struct {
				seat LaneSeat
				key  string
			}
			points := make([]point, len(members))
			for index, seat := range members {
				points[index] = point{seat, ringPoint(lane, seat.SeatID) + "\n" + seat.SeatID}
			}
			sort.SliceStable(points, func(i, j int) bool { return points[i].key < points[j].key })
			r := &ring{held: map[string]int{}}
			senderCount := len(sendersOf[name])
			r.cap = (fanout*senderCount + len(members) - 1) / len(members)
			for _, p := range points {
				r.keys = append(r.keys, p.key)
				r.seats = append(r.seats, p.seat)
			}
			rings[name] = r
		}
		for _, sender := range senders {
			r := rings[instance(sender)]
			if r == nil {
				continue
			}
			start := firstAbove(r.keys, ringPoint(lane, sender.SeatID)+"\n"+sender.SeatID)
			var picked []LaneSeat
			for step := 0; step < len(r.seats) && len(picked) < fanout; step++ {
				receiver := r.seats[(start+step)%len(r.seats)]
				if receiver.SeatID == sender.SeatID {
					continue
				}
				if r.held[receiver.SeatID] >= r.cap {
					continue
				}
				r.held[receiver.SeatID]++
				picked = append(picked, receiver)
			}
			sort.SliceStable(picked, func(i, j int) bool { return place[picked[i].SeatID] < place[picked[j].SeatID] })
			for _, receiver := range picked {
				pairs = append(pairs, LanePair{From: sender.SeatID, To: receiver.SeatID})
			}
		}
	}
	return pairs
}

func targetShard(spec string, from *int, toShards int) (int, bool) {
	switch spec {
	case "first":
		return 0, true
	case "last":
		return toShards - 1, true
	}
	if from == nil {
		return 0, false
	}
	switch spec {
	case "same":
		return *from, true
	case "next":
		return *from + 1, true
	case "prev":
		return *from - 1, true
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(spec, "+"))
	if err != nil {
		return 0, false
	}
	return *from + offset, true
}

func ringPoint(lane, seat string) string {
	sum := sha256.Sum256([]byte(StreamPairHashDomain + "\n" + lane + "\n" + seat))
	return hex.EncodeToString(sum[:])
}

func firstAbove(keys []string, key string) int {
	index := sort.Search(len(keys), func(i int) bool { return keys[i] > key })
	if index == len(keys) {
		return 0
	}
	return index
}

func bucket(seats []LaneSeat, keyOf func(LaneSeat) string) map[string][]LaneSeat {
	buckets := map[string][]LaneSeat{}
	for _, seat := range seats {
		key := keyOf(seat)
		buckets[key] = append(buckets[key], seat)
	}
	return buckets
}

func bucketOrder(seats []LaneSeat, keyOf func(LaneSeat) string) []string {
	seen := map[string]bool{}
	var order []string
	for _, seat := range seats {
		if key := keyOf(seat); !seen[key] {
			seen[key] = true
			order = append(order, key)
		}
	}
	return order
}

type StreamPlan struct {
	Roles   map[string]StreamPlanRole  `json:"roles"`
	Streams map[string]LaneRule        `json:"streams"`
	Groups  map[string]StreamPlanGroup `json:"groups"`
}

type StreamPlanRole struct {
	Count struct {
		Max int `json:"max"`
	} `json:"count"`
	Shards *struct {
		Count int `json:"count"`
		Auto  *struct {
			Max int `json:"max"`
		} `json:"auto"`
	} `json:"shards"`
}

type StreamPlanGroup struct {
	Role        string `json:"role"`
	By          string `json:"by"`
	WholeChains bool   `json:"whole_chains"`
	Chains      *struct {
		Max int `json:"max"`
	} `json:"chains"`
}

func FullestLaneDirectory(plan StreamPlan) LaneDirectory {
	names := map[string]bool{}
	for _, lane := range plan.Streams {
		names[lane.From], names[lane.To] = true, true
	}
	for _, group := range plan.Groups {
		names[group.Role] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	directory := LaneDirectory{Shards: map[string]int{}}
	groupNames := make([]string, 0, len(plan.Groups))
	for name := range plan.Groups {
		groupNames = append(groupNames, name)
	}
	sort.Strings(groupNames)
	for _, name := range sorted {
		role, found := plan.Roles[name]
		if !found {
			continue
		}
		count, seats := 0, role.Count.Max
		if role.Shards != nil {
			count = role.Shards.Count
			if role.Shards.Auto != nil {
				count, seats = role.Shards.Auto.Max, role.Shards.Auto.Max
			}
			directory.Shards[name] = count
		}
		for index := range seats {
			var shard *int
			if count > 0 {
				value := index % count
				shard = &value
			}
			instances := map[string]string{}
			for _, groupName := range groupNames {
				group := plan.Groups[groupName]
				if group.Role != name {
					continue
				}
				instances[groupName] = fullestInstance(group, index, shard, count)
			}
			directory.Seats = append(directory.Seats, LaneSeat{SeatID: name + "/" + strconv.Itoa(index), Role: name, Shard: shard, Groups: instances})
		}
	}
	return directory
}

func fullestInstance(group StreamPlanGroup, index int, shard *int, count int) string {
	if group.By == "shard" {
		if shard == nil {
			return "0"
		}
		return strconv.Itoa(*shard)
	}
	if group.WholeChains && count > 0 && group.Chains != nil {
		return strconv.Itoa(index / count / group.Chains.Max)
	}
	return "0"
}
