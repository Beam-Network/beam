package usage

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	mc "github.com/Beam-Network/beam/internal/workload/contracts/mediacontracts"
)

type receiptClient struct {
	b        *bench
	key      ed25519.PrivateKey
	c        *Connection
	sequence int64
}

func boundConnection(t *testing.T, b *bench, nonce string) *receiptClient {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	identity, kind := "user-"+nonce, mc.KindHuman
	connection := b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Kind: &kind, Direction: DirectionEgress, Transport: TransportWHEP,
		Detached: true, ReceiptKey: mc.B64URL(key.Public().(ed25519.PublicKey))})
	connection.Connect()
	return &receiptClient{b: b, key: key, c: connection}
}

func (r *receiptClient) sign(connectedMS, bytes int64) string {
	return r.signFrom("", connectedMS, bytes)
}

func (r *receiptClient) signFrom(peer string, connectedMS, bytes int64) string {
	r.sequence++
	value, err := mc.SignReceipt(mc.Receipt{Session: "msn_bench", Node: "node-1", Connection: r.c.ID(), Nonce: *r.c.info.TokenNonce,
		Sequence: r.sequence, ConnectedMS: connectedMS, MediaBytes: bytes, Peer: peer}, r.key)
	if err != nil {
		r.b.t.Fatal(err)
	}
	return value
}

func TestOneReceiptAMinute(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	client := boundConnection(t, b, "nonce-throttled-001")
	var bytes int64
	b.run(1800, func(second int) {
		client.c.AddRTP(250_000, 250_000, 0)
		bytes += 250_000
		if second%60 == 59 {
			if err := client.c.Receipt(client.sign(int64(second)*1000, bytes*97/100)); err != nil {
				t.Fatal(second, err)
			}
		}
		if reason := client.c.ReceiptRefusal(); reason != "" {
			t.Fatalf("refused at %d s: %s", second, reason)
		}
	})
	for index, report := range b.v2s {
		row := report.Connections[0]
		if row.Receipt == nil || row.Receipt.ReceivedMS < report.PeriodStartMS || row.Receipt.ReceivedMS > report.PeriodEndMS {
			t.Fatalf("report %d: receipt %+v", index, row.Receipt)
		}
		receipt, err := mc.VerifyReceipt(row.Receipt.Value, client.c.info.ReceiptKey, mc.ReceiptBinding{Session: "msn_bench", Node: "node-1",
			Connection: client.c.ID(), Nonce: "nonce-throttled-001"})
		if err != nil || receipt.Sequence != int64(index+1) {
			t.Fatalf("report %d: %+v %v", index, receipt, err)
		}
	}
}

func TestReceiptPeer(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	plain, client := boundConnection(t, b, "nonce-plain-0000001"), boundConnection(t, b, "nonce-peer-00000001")
	longestHost := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("b", 61)
	peers := []string{"203.0.113.7", "2001:db8::7", "w7k2m9.edge.example.net", longestHost}
	signed := map[string]string{}
	var bytes int64
	b.run(600, func(second int) {
		plain.c.AddRTP(0, 250_000, 0)
		client.c.AddRTP(0, 250_000, 0)
		bytes += 250_000
		if second%20 == 19 {
			if err := plain.c.Receipt(plain.sign(int64(second)*1000, bytes)); err != nil {
				t.Fatal(second, err)
			}
			peer := peers[second/20%len(peers)]
			value := client.signFrom(peer, int64(second)*1000, bytes)
			if err := client.c.Receipt(value); err != nil {
				t.Fatal(second, peer, err)
			}
			signed[value] = peer
		}
		if plain.c.ReceiptRefusal() != "" || client.c.ReceiptRefusal() != "" {
			t.Fatalf("refused at %d s: %q, %q", second, plain.c.ReceiptRefusal(), client.c.ReceiptRefusal())
		}
	})
	without, _ := b.usage(plain.c.ID())
	if peerUsage, _ := b.usage(client.c.ID()); peerUsage.ConnectedMS != without.ConnectedMS || peerUsage.MediaMS != without.MediaMS ||
		peerUsage.MediaBytes != without.MediaBytes || peerUsage.OverheadBytes != without.OverheadBytes || *peerUsage.ClassBytes != *without.ClassBytes {
		t.Fatalf("with a peer %+v, without %+v", peerUsage, without)
	}
	rows := 0
	for _, report := range b.v2s {
		for _, row := range report.Connections {
			if row.ConnectionID != client.c.ID() || row.Receipt == nil {
				continue
			}
			peer, known := signed[row.Receipt.Value]
			receipt, err := mc.VerifyReceipt(row.Receipt.Value, client.c.info.ReceiptKey, mc.ReceiptBinding{Session: "msn_bench", Node: "node-1",
				Connection: client.c.ID(), Nonce: "nonce-peer-00000001"})
			if !known || err != nil || receipt.Peer != peer {
				t.Fatalf("row receipt %+v: %v", receipt, err)
			}
			rows++
		}
	}
	if rows == 0 {
		t.Fatal("no receipt reported")
	}
}

func TestReceiptMissing(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart)
	never, stops := boundConnection(t, b, "nonce-never-0000001"), boundConnection(t, b, "nonce-stops-0000001")
	identity, nonce := "user-1", "nonce-unbound-0001"
	unbound := b.reporter.Open(ConnectionInfo{TokenNonce: &nonce, Identity: &identity, Direction: DirectionEgress, Transport: TransportWHEP})
	b.run(300, func(second int) {
		if second == 60 {
			if err := stops.c.Receipt(stops.sign(60_000, 0)); err != nil {
				t.Fatal(err)
			}
		}
		want := func(refused bool) string {
			if refused {
				return "receipt_missing"
			}
			return ""
		}
		if got := never.c.ReceiptRefusal(); got != want(second > 120) {
			t.Fatalf("never signed, %d s: %q", second, got)
		}
		if got := stops.c.ReceiptRefusal(); got != want(second > 180) {
			t.Fatalf("stopped at 60 s, %d s: %q", second, got)
		}
		if got := unbound.ReceiptRefusal(); got != "" {
			t.Fatalf("an unbound connection: %q", got)
		}
	})
	if err := unbound.Receipt(never.sign(0, 0)); !errors.Is(err, ErrReceiptUnbound) || ReceiptCode(err) != "receipt_unbound" {
		t.Fatal(err)
	}

	never.c.NoteReceiptRefusal("receipt_missing")
	never.c.NoteReceiptRefusal("receipt_missing")
	if b.reporter.ReceiptRefusals() != 1 {
		t.Fatal(b.reporter.ReceiptRefusals())
	}

	never.c.Close()
	if err := never.c.Receipt(never.sign(0, 0)); ReceiptCode(err) != "receipt_connection" || never.c.ReceiptRefusal() != "" {
		t.Fatal(err)
	}
}

func TestReceiptMismatch(t *testing.T) {
	for name, hide := range map[string]func(ms, bytes int64) (int64, int64){
		"bytes": func(ms, bytes int64) (int64, int64) { return ms, bytes * 7 / 10 },
		"time":  func(ms, bytes int64) (int64, int64) { return ms * 7 / 10, bytes },
	} {
		b := newBench(t, mc.RoleSFU, benchStart)
		client := boundConnection(t, b, "nonce-mismatch-0001")
		refused := 0
		var bytes int64
		b.run(200, func(second int) {
			client.c.AddRTP(0, 250_000, 0)
			bytes += 250_000
			if second%20 == 0 {
				if err := client.c.Receipt(client.sign(hide(int64(second)*1000, bytes))); err != nil {
					t.Fatal(err)
				}
			}
			if client.c.ReceiptRefusal() == "receipt_mismatch" && refused == 0 {
				refused = second
			}
		})
		if refused < 60 || refused > 80 {
			t.Fatalf("%s: refused at %d s", name, refused)
		}
	}
}

func TestOnlyAnAgreeingReceiptRenews(t *testing.T) {
	for _, check := range []struct {
		name            string
		at, share, want int64
	}{{"nothing signed", 59, 0, 121}, {"honest at 59 s", 59, 100, 180}, {"honest at 100 s", 100, 100, 221}, {"half at 59 s", 59, 50, 121},
		{"within the tolerance", 59, 85, 180}} {
		b := newBench(t, mc.RoleSFU, benchStart)
		client := boundConnection(t, b, "nonce-renews-000001")
		refused, bytes := int64(-1), int64(0)
		b.run(300, func(second int) {
			if int64(second) == check.at {
				if err := client.c.Receipt(client.sign(check.at*1000, bytes*check.share/100)); err != nil {
					t.Fatal(err)
				}
			}
			client.c.AddRTP(0, 250_000, 0)
			bytes += 250_000
			if refused < 0 && client.c.ReceiptRefusal() != "" {
				refused = int64(second)
			}
		})
		if refused != check.want {
			t.Fatalf("%s: refused at %d s, want %d", check.name, refused, check.want)
		}

		reported := false
		for _, report := range b.v2s {
			reported = reported || report.Connections[0].Receipt != nil
		}
		if !reported {
			t.Fatal(check.name, "not reported")
		}
	}
}

func TestReceiptAcrossCuts(t *testing.T) {
	b := newBench(t, mc.RoleSFU, benchStart.Add(59*time.Minute))
	client := boundConnection(t, b, "nonce-hour-00000001")
	var bytes, connected int64
	b.run(240, func(second int) {
		switch second {
		case 80:
			client.c.Disconnect()
		case 95:
			client.c.Connect()
		}
		if second < 80 || second >= 95 {
			client.c.AddRTP(0, 100_000, 0)
			bytes += 100_000
			connected += 1000
			if second%20 == 10 {
				if err := client.c.Receipt(client.sign(connected, bytes)); err != nil {
					t.Fatal(second, err)
				}
			}
		}
		if reason := client.c.ReceiptRefusal(); reason != "" {
			t.Fatal(second, reason)
		}
	})

	b.now = b.now.Add(200 * time.Millisecond)
	if err := client.c.Receipt(client.sign(connected, bytes)); err != nil && !errors.Is(err, mc.ErrReceiptRateLimited) {
		t.Fatal(err)
	}
	client.c.mu.Lock()
	late := client.c.takeReceipt(b.now.UnixMilli() - 100)
	client.c.mu.Unlock()
	if late != nil && late.ReceivedMS > b.now.UnixMilli()-100 {
		t.Fatal("a receipt of the next period")
	}
}
