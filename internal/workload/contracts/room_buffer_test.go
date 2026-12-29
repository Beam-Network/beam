package contracts

import "testing"

func TestRoomBufferReservesTheSourceWindow(t *testing.T) {
	const mib = int64(1 << 20)
	for _, test := range []struct {
		name                string
		fileSize, chunkSize int64
		reserved            int64
		window              int64
	}{

		{"model-sized object", 475 * mib, 40 * mib, 4*40*mib + 32*mib, 4},

		{"two-chunk file", 80 * mib, 40 * mib, 2*40*mib + 32*mib, 2},

		{"one short chunk", 10 * mib, 40 * mib, 10*mib + 32*mib, 1},
	} {
		if got := RoomBufferMemoryBytes(test.fileSize, test.chunkSize); got != test.reserved {
			t.Fatalf("%s: RoomBufferMemoryBytes=%d, want %d", test.name, got, test.reserved)
		}
		if got := RoomSourceWindow(test.fileSize, test.chunkSize, test.reserved); got != test.window {
			t.Fatalf("%s: RoomSourceWindow=%d, want %d", test.name, got, test.window)
		}
	}

	if got := RoomSourceWindow(475*mib, 40*mib, 40*mib+32*mib); got != 1 {
		t.Fatalf("one-chunk reservation window=%d", got)
	}
	if got := RoomSourceWindow(475*mib, 40*mib, 40*mib+32*mib-1); got != 0 {
		t.Fatalf("undersized reservation window=%d", got)
	}

	if got := RoomSourceWindow(475*mib, 40*mib, 1<<40); got != RoomSourceWindowChunks {
		t.Fatalf("large reservation window=%d", got)
	}
	if RoomBufferMemoryBytes(0, 40*mib) != 0 || RoomSourceWindow(0, 40*mib, 1<<30) != 0 {
		t.Fatal("an empty file reserves and holds nothing")
	}
}
