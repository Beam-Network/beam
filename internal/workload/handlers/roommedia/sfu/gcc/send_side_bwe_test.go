// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package gcc

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
)

type passPacer struct {
	writers map[uint32]interceptor.RTPWriter
}

func newPassPacer() *passPacer { return &passPacer{writers: map[uint32]interceptor.RTPWriter{}} }

func (p *passPacer) AddStream(ssrc uint32, writer interceptor.RTPWriter) { p.writers[ssrc] = writer }

func (p *passPacer) SetTargetBitrate(int) {}

func (p *passPacer) Write(header *rtp.Header, payload []byte, attributes interceptor.Attributes) (int, error) {
	writer, ok := p.writers[header.SSRC]
	if !ok {
		return 0, fmt.Errorf("%w: %d", ErrUnknownStream, header.SSRC)
	}

	return writer.Write(header, payload, attributes)
}

func (p *passPacer) Close() error { return nil }

type mockTWCCResponder struct {
	bwe     *SendSideBWE
	rtpChan chan []byte
}

func (m *mockTWCCResponder) Read(out []byte, _ interceptor.Attributes) (int, interceptor.Attributes, error) {
	pkt := <-m.rtpChan
	copy(out, pkt)

	return len(pkt), nil, nil
}

func (m *mockTWCCResponder) Write(pkts []rtcp.Packet, attributes interceptor.Attributes) (int, error) {
	return 0, m.bwe.WriteRTCP(pkts, attributes)
}

type mockGCCWriteStream struct {
	twccResponder *mockTWCCResponder
	t             *testing.T
}

func (m *mockGCCWriteStream) Write(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
	m.t.Helper()
	pkt, err := (&rtp.Packet{Header: *header, Payload: payload}).Marshal()
	if err != nil {
		m.t.Errorf("%v", err)
	}

	m.twccResponder.rtpChan <- pkt

	return 0, err
}

func TestSendSideBWE(t *testing.T) {
	buffer := make([]byte, 1500)
	rtpPayload := make([]byte, 1460)
	streamInfo := &interceptor.StreamInfo{
		SSRC:                1,
		RTPHeaderExtensions: []interceptor.RTPHeaderExtension{{URI: transportCCURI, ID: 1}},
	}

	bwe, err := NewSendSideBWE(newPassPacer(), WithLoggerFactory(logging.NewDefaultLoggerFactory()))
	if err != nil {
		t.Fatalf("%v", err)
	}
	if bwe == nil {
		t.Fatalf("bwe is nil")
	}

	gccMock := &mockGCCWriteStream{
		twccResponder: &mockTWCCResponder{
			bwe,
			make(chan []byte, 500),
		},
		t: t,
	}

	twccSender, err := (&twcc.SenderInterceptorFactory{}).NewInterceptor("")
	if err != nil {
		t.Fatalf("%v", err)
	}
	if twccSender == nil {
		t.Fatalf("twccSender is nil")
	}

	twccInboundRTP := twccSender.BindRemoteStream(streamInfo, gccMock.twccResponder)
	twccSender.BindRTCPWriter(gccMock.twccResponder)

	if got, want := bwe.GetTargetBitrate(), latestBitrate; !reflect.DeepEqual(got, want) {
		t.Fatalf("bwe.GetTargetBitrate() = %v, want %v", got, want)
	}
	if len(bwe.GetStats()) == 0 {
		t.Fatalf("bwe.GetStats() is empty")
	}

	rtpWriter := bwe.AddStream(streamInfo, gccMock)
	if rtpWriter == nil {
		t.Fatalf("rtpWriter is nil")
	}

	twccWriter := twcc.HeaderExtensionInterceptor{}
	rtpWriter = twccWriter.BindLocalStream(streamInfo, rtpWriter)

	time.Sleep(5 * time.Millisecond)

	for i := 0; i <= 100; i++ {
		_, err = rtpWriter.Write(&rtp.Header{SSRC: 1, Extensions: []rtp.Extension{}}, rtpPayload, nil)
		if err != nil {
			t.Errorf("%v", err)
		}
		_, _, err = twccInboundRTP.Read(buffer, nil)
		if err != nil {
			t.Errorf("%v", err)
		}
		if i%5 == 4 {
			time.Sleep(10 * time.Millisecond)
		}
	}

	deadline := time.Now().Add(time.Second)
	for bwe.GetTargetBitrate() <= latestBitrate && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := bwe.GetTargetBitrate(); got <= latestBitrate {
		t.Fatalf("target bitrate %d after a clean stream, want above %d", got, latestBitrate)
	}
}

func TestSendSideBWE_ErrorOnWriteRTCPAtClosedState(t *testing.T) {
	bwe, err := NewSendSideBWE(newPassPacer())
	if err != nil {
		t.Fatalf("%v", err)
	}
	if bwe == nil {
		t.Fatalf("bwe is nil")
	}

	pkts := []rtcp.Packet{&rtcp.TransportLayerCC{}}
	if err := bwe.WriteRTCP(pkts, nil); err != nil {
		t.Fatalf("bwe.WriteRTCP(pkts, nil): %v", err)
	}
	if bwe.isClosed() {
		t.Fatalf("bwe.isClosed() is true")
	}
	if err := bwe.Close(); err != nil {
		t.Fatalf("bwe.Close(): %v", err)
	}
	if err := bwe.WriteRTCP(pkts, nil); !errors.Is(err, ErrSendSideBWEClosed) {
		t.Fatalf("bwe.WriteRTCP(pkts, nil) = %v, want %v", err, ErrSendSideBWEClosed)
	}
	if !bwe.isClosed() {
		t.Fatalf("bwe.isClosed() is false")
	}
}

func BenchmarkSendSideBWE_WriteRTCP(b *testing.B) {
	numSequencesPerTwccReport := []int{10, 100, 500, 1000}

	for _, count := range numSequencesPerTwccReport {
		b.Run(fmt.Sprintf("num_sequences=%d", count), func(b *testing.B) {
			bwe, err := NewSendSideBWE(newPassPacer())
			if err != nil {
				b.Fatalf("%v", err)
			}
			if bwe == nil {
				b.Fatalf("bwe is nil")
			}

			recorder := twcc.NewRecorder(5000)
			seq := uint16(0)
			arrivalTime := int64(0)

			for i := 0; i < b.N; i++ {

				seqs := rand.Intn(count/2) + count
				for range seqs {
					seq++

					if rand.Intn(5) != 0 { //nolint:gosec
						arrivalTime += int64(rtcp.TypeTCCDeltaScaleFactor * (rand.Intn(128) + 1)) //nolint:gosec
						recorder.Record(5000, seq, arrivalTime)
					}
				}

				rtcpPackets := recorder.BuildFeedbackPacket()
				if got, want := len(rtcpPackets), 1; got != want {
					b.Fatalf("len(rtcpPackets) = %d, want %d", got, want)
				}

				if err := bwe.WriteRTCP(rtcpPackets, nil); err != nil {
					b.Fatalf("bwe.WriteRTCP(rtcpPackets, nil): %v", err)
				}
			}

			if err := bwe.Close(); err != nil {
				b.Fatalf("bwe.Close(): %v", err)
			}
		})
	}
}
