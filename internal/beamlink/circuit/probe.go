package circuit

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
)

const ProbeTimeout = 10 * time.Second

func ProbeEndpoint(ctx context.Context, endpoint, nodeID string, refuse func(netip.Addr) error) error {
	if endpoint == "" || nodeID == "" {
		return errors.New("a probe needs an endpoint and a node_id")
	}
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	certificate, err := nodeCertificate(NodeID(privateKey.Public().(ed25519.PublicKey)), privateKey)
	if err != nil {
		return err
	}
	config := &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{MuxALPN, ALPN},
		Certificates:       []tls.Certificate{certificate},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			return verifyPeerState(state, nodeID, MuxALPN, ALPN)
		},
	}
	probeContext, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	netDialer := &net.Dialer{}
	if refuse != nil {
		netDialer.Control = func(_, address string, _ syscall.RawConn) error {
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			return refuse(addrPort.Addr().Unmap())
		}
	}
	dialer := tls.Dialer{NetDialer: netDialer, Config: config}
	connection, err := dialer.DialContext(probeContext, "tcp", endpoint)
	if err != nil {
		return err
	}
	return connection.Close()
}

func RefuseLocalAddress(address netip.Addr) error {
	if address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() ||
		address.IsInterfaceLocalMulticast() || address.IsMulticast() || address.IsUnspecified() {
		return fmt.Errorf("refused to probe %s: a loopback, link-local, unspecified or multicast address", address)
	}
	return nil
}
