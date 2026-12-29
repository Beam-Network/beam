package main

import (
	"strings"
	"testing"
)

func TestRoomNetPortEnablesTheRoomNetworkInOneSetting(t *testing.T) {
	f := parseWorkerFlags([]string{"--capabilities", "room.transfer", "--room-net-port", "9482", "--public-ip", "203.0.113.7"})
	if f.roomNetAddr != ":9482" || f.roomNetAdvertiseAddr != "203.0.113.7:9482" {
		t.Fatalf("listen %q, advertise %q", f.roomNetAddr, f.roomNetAdvertiseAddr)
	}
	if f.capabilityList != "room.transfer,room.net,room.net.direct.v1" {
		t.Fatalf("capabilities = %q", f.capabilityList)
	}
	if _, _, err := resolveRoomsPlane(f, splitList(f.capabilityList)); err != nil {
		t.Fatalf("the rooms plane refuses the short form: %v", err)
	}
}

func TestRoomNetPortTakesTheMediaIPAndKeepsExplicitAddresses(t *testing.T) {
	f := parseWorkerFlags([]string{"--capabilities", "room.transfer", "--room-net-port", "9482", "--media-public-ip", "198.51.100.2"})
	if f.roomNetAdvertiseAddr != "198.51.100.2:9482" {
		t.Fatalf("advertise %q", f.roomNetAdvertiseAddr)
	}
	f = parseWorkerFlags([]string{"--capabilities", "room.transfer", "--room-net-port", "9482", "--public-ip", "203.0.113.7",
		"--room-net-addr", "10.0.0.5:9000", "--room-net-advertise-addr", "relay.example:9000"})
	if f.roomNetAddr != "10.0.0.5:9000" || f.roomNetAdvertiseAddr != "relay.example:9000" {
		t.Fatalf("listen %q, advertise %q", f.roomNetAddr, f.roomNetAdvertiseAddr)
	}
}

func TestRoomNetAloneEnablesItsDirectCapability(t *testing.T) {
	f := parseWorkerFlags([]string{"--capabilities", "room.net", "--room-net-addr", ":9482", "--room-net-advertise-addr", "203.0.113.7:9482"})
	if f.capabilityList != "room.net,room.net.direct.v1" {
		t.Fatalf("capabilities = %q", f.capabilityList)
	}
	f = parseWorkerFlags([]string{"--capabilities", "room.net.direct.v1,room.net"})
	if f.capabilityList != "room.net.direct.v1,room.net" {
		t.Fatalf("both given were changed: %q", f.capabilityList)
	}
}

func TestRoomNetPortWithoutAPublicIPSaysWhatIsMissing(t *testing.T) {
	f := parseWorkerFlags([]string{"--capabilities", "room.transfer", "--room-net-port", "9482"})
	_, _, err := resolveRoomsPlane(f, splitList(f.capabilityList))
	if err == nil || !strings.Contains(err.Error(), "--public-ip") {
		t.Fatalf("err = %v", err)
	}
}

func TestRoomNetPortAdvertisesTheBoundPortOfAnExplicitListenAddress(t *testing.T) {
	f := parseWorkerFlags([]string{"--room-net-port", "9500", "--public-ip", "203.0.113.7", "--room-net-addr", ":9482"})
	if f.roomNetAdvertiseAddr != "203.0.113.7:{port}" {
		t.Fatalf("advertise %q", f.roomNetAdvertiseAddr)
	}
}

func TestRoomNetPortDoesNotListTheCapabilityTwice(t *testing.T) {
	f := parseWorkerFlags([]string{"--capabilities", "room.net,room.net.direct.v1", "--room-net-port", "9482", "--public-ip", "203.0.113.7"})
	if f.capabilityList != "room.net,room.net.direct.v1" {
		t.Fatalf("capabilities = %q", f.capabilityList)
	}
}

func TestABadRoomNetPortIsRefused(t *testing.T) {
	f := workerFlags{roomNetPort: 70000}
	if err := f.applyRoomNetwork(); err == nil {
		t.Fatal("port 70000 accepted")
	}
	t.Setenv("BEAM_ROOM_NET_PORT", "9482x")
	f = workerFlags{}
	if err := f.applyRoomNetwork(); err == nil || !strings.Contains(err.Error(), "BEAM_ROOM_NET_PORT") {
		t.Fatalf("err = %v", err)
	}
}
