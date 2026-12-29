package runcontrol

import (
	"fmt"
	"strings"
)

const (
	MaxReshapeGPUs = 1_024
	MaxShapeGroups = MaxEntryItems
	MaxShapeSeats  = MaxEntryItems
)

var (
	shapeKind = enum("single", "islands", "scattered")

	shapeContext = refine(object(
		req("decision", integer(1, 1000)),
		req("kind", shapeKind),
		req("seats", integer(1, MaxShapeSeats)),
		req("gpus", object(req("count", integer(1, 64)), req("offset", integer(0, MaxReshapeGPUs-1)), req("total", integer(1, MaxReshapeGPUs)))),
		req("outer", enum("merge", "adopt")),
	), func(c *checker, path string, value any) {
		shape := dict(value)
		gpus := dict(shape["gpus"])
		if number(gpus["offset"])+number(gpus["count"]) > number(gpus["total"]) {
			c.fail(InvalidValue, at(at(path, "gpus"), "offset"), "a seat's GPU slots are within the run's GPUs")
		}
		single := shape["kind"] == "single"
		if single != (number(shape["seats"]) == 1) {
			c.fail(InvalidValue, at(path, "kind"), "a single shape has one seat, and only it")
		}
		if shape["outer"] == "adopt" && !single {
			c.fail(InvalidValue, at(path, "outer"), "only a single seat's contribution is adopted")
		}
		if single && number(gpus["count"]) != number(gpus["total"]) {
			c.fail(InvalidValue, at(at(path, "gpus"), "total"), "a single seat holds the run's GPUs")
		}
	})

	shapeSource = union("kind", map[any]node{
		"orchestrator": object(req("kind", enum("orchestrator")), req("hotkey", hotkey)),
		"org-agent":    object(req("kind", enum("org-agent")), req("agent_id", agentID)),
		"room-member":  object(req("kind", enum("room-member")), req("member_id", roomMemberID), req("agent_id", agentID)),
	})
)

func number(value any) float64 {
	switch typed := value.(type) {
	case int64:
		return float64(typed)
	case float64:
		return typed
	}
	return 0
}

func checkShapeDecided(c *checker, path string, body map[string]any) {
	groups := list(dict(body["supply"])["groups"])
	seats := list(body["seats"])
	offset := 0.0
	taken := map[int]int{}
	allOne := true
	for index, raw := range seats {
		seat := dict(raw)
		seatPath := at(at(path, "seats"), fmt.Sprint(index))
		if number(seat["ordinal"]) != float64(index) {
			c.fail(InvalidValue, at(seatPath, "ordinal"), "seats are in ordinal order from 0")
		}
		if number(seat["offset"]) != offset {
			c.fail(InvalidValue, at(seatPath, "offset"), "a seat's offset is the GPUs of the seats before it")
		}
		gpus := number(seat["gpus"])
		offset += gpus
		if gpus != 1 {
			allOne = false
		}
		group := int(number(seat["group"]))
		if group >= len(groups) {
			c.fail(ReferenceUnknown, at(seatPath, "group"), fmt.Sprintf("the supply has no group %d", group))
			continue
		}
		owner := dict(groups[group])
		if gpus > number(owner["free"]) {
			c.fail(InvalidValue, at(seatPath, "gpus"), fmt.Sprintf("a seat holds at most its group's %v free GPUs", owner["free"]))
		}
		taken[group]++
		if float64(taken[group]) > number(owner["workers"]) {
			c.fail(InvalidValue, at(seatPath, "group"), fmt.Sprintf("group %d has %v host(s): one seat each", group, owner["workers"]))
		}
	}
	if number(body["total_gpus"]) != offset {
		c.fail(InvalidValue, at(path, "total_gpus"), "total_gpus is the seats' GPUs")
	}
	kind := "islands"
	if len(seats) == 1 {
		kind = "single"
	} else if allOne {
		kind = "scattered"
	}
	if body["kind"] != kind {
		c.fail(InvalidValue, at(path, "kind"), fmt.Sprintf("%d seat(s) are %s", len(seats), kind))
	}
	keys := make([]any, 0, len(groups))
	for _, raw := range groups {
		group := dict(raw)
		source := dict(group["source"])
		keys = append(keys, strings.Join([]string{fmt.Sprint(source["kind"]), fmt.Sprint(source["hotkey"]), fmt.Sprint(source["agent_id"]), fmt.Sprint(source["member_id"]),
			fmt.Sprint(group["model"]), fmt.Sprint(number(group["vram_bytes"])), fmt.Sprint(number(group["free"]))}, "|"))
	}
	checkUnique(c, at(at(path, "supply"), "groups"), keys, "supply groups")
}
