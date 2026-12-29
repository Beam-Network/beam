package usage

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

func TestTransportIntervals(t *testing.T) {

	line := newTransport()
	line.connect(0)
	line.lose(20_000)
	line.connect(31_500)
	line.end(50_000)
	if got := line.cut(60_000); !reflect.DeepEqual(got, []mc.UsageInterval{{0, 20_000}, {31_500, 50_000}}) || line.total(60_000) != 38_500 {
		t.Fatalf("%v, %d ms", got, line.total(60_000))
	}

	line = newTransport()
	line.connect(0)
	line.lose(10_000)
	line.connect(10_999)
	line.lose(20_000)
	line.connect(21_000)
	if got := line.cut(30_000); !reflect.DeepEqual(got, []mc.UsageInterval{{0, 20_000}, {21_000, 30_000}}) {
		t.Fatal(got)
	}

	line = newTransport()
	line.connect(1_000)
	line.lose(5_000)
	line.end(12_000)
	if got := line.cut(60_000); !reflect.DeepEqual(got, []mc.UsageInterval{{1_000, 5_000}}) {
		t.Fatal(got)
	}

	line = newTransport()
	line.connect(0)
	line.lose(59_000)
	if got := line.cut(60_000); !reflect.DeepEqual(got, []mc.UsageInterval{{0, 59_000}}) {
		t.Fatal(got)
	}
	if got := line.cut(120_000); got != nil {
		t.Fatal(got)
	}
	line.connect(130_000)
	if got := line.cut(180_000); !reflect.DeepEqual(got, []mc.UsageInterval{{130_000, 180_000}}) || line.total(180_000) != 109_000 {
		t.Fatal(got, line.total(180_000))
	}

	line = newTransport()
	line.connect(0)
	line.lose(60_100)
	line.connect(62_000)
	if got := line.cut(60_000); !reflect.DeepEqual(got, []mc.UsageInterval{{0, 60_000}}) {
		t.Fatal(got)
	}
	line.end(63_000)
	if got := line.cut(120_000); !reflect.DeepEqual(got, []mc.UsageInterval{{60_000, 60_100}, {62_000, 63_000}}) {
		t.Fatal(got)
	}

	line.connect(130_000)
	if line.total(200_000) != 61_100 {
		t.Fatal(line.total(200_000))
	}
	line = newTransport()
	line.connect(0)
	line.hole(10_000, 40_000)
	if got := line.cut(60_000); !reflect.DeepEqual(got, []mc.UsageInterval{{0, 10_000}, {40_000, 60_000}}) {
		t.Fatal(got)
	}
}

func TestRequestsAreTheReference(t *testing.T) {
	const target = 6_000
	cuts := []int64{60_000, 120_000, 180_000}
	for seed := int64(0); seed < 2_000; seed++ {
		random := rand.New(rand.NewSource(seed))
		var list []mc.HLSRequest
		for at := int64(random.Intn(3_000)); at < 200_000; {
			end := at + int64(random.Intn(9_000))
			list = append(list, mc.HLSRequest{StartMS: at, EndMS: end})
			at += int64(random.Intn(30_000)) * int64(random.Intn(2))
			at += int64(random.Intn(4_000))
		}
		want := mc.HLSPlayerIntervals(list, target, cuts)
		if got := replay(list, target, cuts); !reflect.DeepEqual(got, want) {
			t.Fatalf("seed %d: %v\n got %v\nwant %v", seed, list, got, want)
		}
	}
}

func replay(list []mc.HLSRequest, target int64, cuts []int64) [][]mc.UsageInterval {
	type event struct {
		at, order int64
		run       func()
	}
	var events []event
	var connections [][]mc.UsageInterval
	var line *requests
	var rows []mc.UsageInterval
	finish := func() {
		line.end(line.reached + 3*target)
		rows = append(rows, line.cut(1<<40)...)
		connections = append(connections, rows)
		line, rows = nil, nil
	}
	owner := map[int]*requests{}
	for index, request := range list {
		events = append(events, event{request.StartMS, 1, func() {
			if line != nil && line.expired(request.StartMS) {
				finish()
			}
			if line == nil {
				line = newRequests(target)
			}
			line.begin(request.StartMS)
			owner[index] = line
		}}, event{request.EndMS, 2, func() { owner[index].finish(request.EndMS) }})
	}
	for _, cut := range cuts {
		events = append(events, event{cut, 0, func() {
			if line != nil {
				rows = append(rows, line.cut(cut)...)
			}
		}})
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].at != events[j].at {
			return events[i].at < events[j].at
		}
		return events[i].order < events[j].order
	})
	for _, event := range events {
		event.run()
	}
	finish()
	return connections
}

func TestObjectLogIsTheReference(t *testing.T) {
	classes := []string{mc.ClassAudio, mc.ClassSD, mc.ClassHD, mc.ClassFHD}
	for seed := int64(0); seed < 2_000; seed++ {
		random := rand.New(rand.NewSource(seed))
		target := int64(1+random.Intn(8)) * 1000
		var objects []mc.HLSObject
		var log objectLog
		for count := random.Intn(40); count > 0; count-- {
			object := mc.HLSObject{DoneMS: int64(random.Intn(60_000)), Class: classes[random.Intn(len(classes))]}
			objects = append(objects, object)
			log.add(object.DoneMS, object.Class)
		}
		connected := []mc.UsageInterval{{int64(random.Intn(10_000)), int64(20_000 + random.Intn(10_000))}, {40_000, int64(45_000 + random.Intn(15_000))}}
		want := mc.HLSClassMS(connected, objects, target)
		if got := log.classMS(connected, target); got != want {
			t.Fatalf("seed %d: %s", seed, fmt.Sprint(got, want, objects))
		}

		log.keep(30_000, target)
		later := []mc.UsageInterval{{30_000, 60_000}}
		if got, want := log.classMS(later, target), mc.HLSClassMS(later, objects, target); got != want {
			t.Fatalf("seed %d after a cut: %v %v", seed, got, want)
		}
	}
}
