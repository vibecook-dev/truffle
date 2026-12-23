package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// startUDPTestRelay runs the relay over pc and returns the registered owner
// socket plus the relay's loopback address.
func startUDPTestRelay(t *testing.T, pc net.PacketConn) (owner net.PacketConn, relayAddr net.Addr) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	local := udpTestConn(t)
	owner = udpTestConn(t)
	relay := &udpRelay{cancel: cancel}
	if !relay.attach(pc, local) {
		t.Fatal("relay did not attach")
	}
	token := udpRelayToken(bytes.Repeat([]byte{17}, 32), "send-hang")
	done := make(chan struct{})
	go func() { defer close(done); runUDPRelay(ctx, relay, token) }()
	t.Cleanup(func() {
		relay.close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("relay did not stop after close")
		}
	})
	udpTestSend(t, owner, append([]byte(udpRegister), token...), local.LocalAddr())
	if got := udpTestRead(t, owner); string(got) != udpRegistered {
		t.Fatalf("bad ACK: %q", got)
	}
	return owner, local.LocalAddr()
}

// holdingLink queues outbound packets by reference, as Tailscale's netstack
// link endpoint does. A packet therefore counts against the socket's send
// buffer until it is taken off the queue. gVisor's own channel endpoint queues
// a clone, which frees the send buffer at once and hides the hang.
type holdingLink struct {
	*channel.Endpoint
	out chan *stack.PacketBuffer
}

func (l *holdingLink) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	for _, pkt := range pkts.AsSlice() {
		l.out <- pkt.IncRef()
	}
	return pkts.Len(), nil
}

func udpTestFrame(payload []byte) []byte {
	framed := binary.BigEndian.AppendUint16([]byte{100, 64, 0, 2}, 4243)
	return append(framed, payload...)
}

// TestUDPRelaySurvivesFullSendBuffer drives the relay into a real gVisor UDP
// socket, the type tsnet.Server.ListenPacket returns, whose send buffer fills
// on every datagram. gonet.UDPConn.WriteTo registers for "writable" only after
// it has seen a full buffer, so a buffer that drains in between is never
// reported and the write waits forever. The relay must keep sending.
func TestUDPRelaySurvivesFullSendBuffer(t *testing.T) {
	const (
		datagrams = 40_000
		inFlight  = 8
		// Larger than the 4 KiB send buffer set below, so one datagram fills it.
		payloadSize = 5000
		stalled     = 5 * time.Second
	)
	st := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{udp.NewProtocol},
	})
	t.Cleanup(st.Close)
	if err := st.SetOption(tcpip.SendBufferSizeOption{Min: stack.MinBufferSize, Default: stack.MinBufferSize, Max: stack.DefaultMaxBufferSize}); err != nil {
		t.Fatalf("send buffer option: %v", err)
	}
	link := &holdingLink{channel.New(1, 65535, ""), make(chan *stack.PacketBuffer, 2*inFlight)}
	if err := st.CreateNIC(1, link); err != nil {
		t.Fatalf("CreateNIC: %v", err)
	}
	addr := tcpip.AddrFrom4([4]byte{100, 64, 0, 1})
	if err := st.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: addr.WithPrefix(),
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("AddProtocolAddress: %v", err)
	}
	st.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	pc, err := gonet.DialUDP(st, &tcpip.FullAddress{NIC: 1, Addr: addr, Port: 4242}, nil, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("gonet listen: %v", err)
	}

	// Stands in for WireGuard: takes packets off the stack, which frees the
	// send buffer. The varying delay sweeps the release across the race.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var sent atomic.Int64
	go func() {
		for i := 0; ; i++ {
			var pkt *stack.PacketBuffer
			select {
			case pkt = <-link.out:
			case <-ctx.Done():
				return
			}
			for until := time.Now().Add(time.Duration(i%600) * 100 * time.Nanosecond); time.Now().Before(until); {
			}
			pkt.DecRef()
			sent.Add(1)
		}
	}()

	owner, relayAddr := startUDPTestRelay(t, pc)
	frame := udpTestFrame(make([]byte, payloadSize))
	for i := int64(0); i < datagrams; i++ {
		// A small window keeps the loopback sockets from dropping, so every
		// datagram that goes in has to come out.
		for start := time.Now(); i-sent.Load() >= inFlight; {
			if time.Since(start) > stalled {
				t.Fatalf("relay stopped sending: %d datagrams in, %d out, %d queued in the stack, nothing for %v", i, sent.Load(), len(link.out), stalled)
			}
			time.Sleep(time.Microsecond)
		}
		udpTestSend(t, owner, frame, relayAddr)
	}
}

// stuckConn is a socket whose send buffer never drains: every write waits for
// its deadline, or for Close.
type stuckConn struct {
	net.PacketConn
	closed   chan struct{}
	deadline atomic.Int64
	writes   atomic.Int64
}

func (c *stuckConn) SetWriteDeadline(t time.Time) error {
	c.deadline.Store(t.UnixNano())
	return nil
}

func (c *stuckConn) WriteTo([]byte, net.Addr) (int, error) {
	c.writes.Add(1)
	select {
	case <-time.After(time.Until(time.Unix(0, c.deadline.Load()))):
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *stuckConn) Close() error {
	close(c.closed)
	return c.PacketConn.Close()
}

// A buffer that really stays full must keep the datagram waiting rather than
// spin or drop it, and must not keep the relay from closing.
func TestUDPRelayClosesWhileSendBufferStaysFull(t *testing.T) {
	pc := &stuckConn{PacketConn: udpTestConn(t), closed: make(chan struct{})}
	start := time.Now()
	owner, relayAddr := startUDPTestRelay(t, pc)
	udpTestSend(t, owner, udpTestFrame([]byte("x")), relayAddr)
	for pc.writes.Load() < 5 {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("a timed-out write was not retried: %d writes", pc.writes.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if limit := int64(time.Since(start)/(udpSendWait/2)) + 1; pc.writes.Load() > limit {
		t.Fatalf("relay spins on a full buffer: %d writes, want at most %d", pc.writes.Load(), limit)
	}
	// startUDPTestRelay's cleanup closes the relay and fails if it does not stop.
}
