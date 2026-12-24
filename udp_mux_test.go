// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package ice

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v5/internal/fakenet"
	"github.com/pion/logging"
	"github.com/pion/stun/v5"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/test"
	"github.com/pion/transport/v5/vnet"
	"github.com/stretchr/testify/require"
)

const (
	udpMuxTestIP1    = "192.0.2.1"
	udpMuxTestIP2    = "192.0.2.2"
	udpMuxTestPeerIP = "192.0.2.3"
)

type udpMuxTestCase struct {
	name      string
	network   string
	listenIP  net.IP
	connectIP net.IP
}

func newUDPMuxTestVNet(t *testing.T, muxIPs ...string) (*vnet.Net, *vnet.Net, func()) {
	t.Helper()
	cidr, peerIP := "192.0.2.0/24", udpMuxTestPeerIP
	if len(muxIPs) > 0 && netip.MustParseAddr(muxIPs[0]).Is6() {
		cidr, peerIP = "2001:db8::/64", "2001:db8::3"
	}
	router, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: cidr, LoggerFactory: logging.NewDefaultLoggerFactory()})
	require.NoError(t, err)
	muxNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: muxIPs})
	require.NoError(t, err)
	peerNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{peerIP}})
	require.NoError(t, err)
	require.NoError(t, router.AddNet(muxNet))
	require.NoError(t, router.AddNet(peerNet))
	require.NoError(t, router.Start())

	return muxNet, peerNet, func() { require.NoError(t, router.Stop()) }
}

func TestUDPMux(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()
	muxNet, err := vnet.NewNet(&vnet.NetConfig{})
	require.NoError(t, err)

	testCases := []udpMuxTestCase{
		{name: "IPv4Loopback", network: udp4, listenIP: net.IPv4(127, 0, 0, 1), connectIP: net.IPv4(127, 0, 0, 1)},
		{name: "IPv6Loopback", network: udp6, listenIP: net.IPv6loopback, connectIP: net.IPv6loopback},
		{name: "Unspecified", network: udp, connectIP: net.IPv4(127, 0, 0, 1)},
		{name: "UnspecifiedIPv6", network: udp, listenIP: net.IPv6unspecified, connectIP: net.IPv6loopback},
		{name: "IPv4Unspecified", network: udp4, listenIP: net.IPv4zero, connectIP: net.IPv4(127, 0, 0, 1)},
		{name: "IPv6Unspecified", network: udp6, listenIP: net.IPv6unspecified, connectIP: net.IPv6loopback},
	}

	for _, subTest := range testCases {
		t.Run(subTest.name, func(t *testing.T) {
			conn, err := muxNet.ListenUDP(subTest.network, &net.UDPAddr{IP: subTest.listenIP})
			require.NoError(t, err)
			udpMux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: conn, Net: muxNet})
			require.NoError(t, err)

			defer func() {
				_ = udpMux.Close()
				_ = conn.Close()
			}()

			require.NotNil(t, udpMux.LocalAddr(), "udpMux.LocalAddr() is nil")

			wg := sync.WaitGroup{}

			wg.Add(1)
			go func() {
				defer wg.Done()
				testMuxConnection(t, udpMux, muxNet, subTest, "ufrag1")
			}()
			testMuxConnection(t, udpMux, muxNet, subTest, "ufrag2")

			wg.Wait()

			require.NoError(t, udpMux.Close())

			// Can't create more connections
			_, err = udpMux.GetConn("failufrag", udpMux.LocalAddr())
			require.Error(t, err)
		})
	}
}

func TestUDPMux_NilUDPConn(t *testing.T) {
	udpMux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: nil})

	require.Nil(t, udpMux)
	require.ErrorIs(t, err, errNilUDPMuxParamsUDPConn)
}

func TestUDPMuxOnUnhandledPacket(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(10 * time.Second).Stop()

	type droppedPacket struct {
		data []byte
		addr netip.AddrPort
	}

	dropped := make(chan droppedPacket, 1)
	udpConn, err := net.ListenUDP(udp4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	mux, err := NewUDPMuxDefault(UDPMuxParams{
		UDPConn: udpConn,
		OnUnhandledPacket: func(data []byte, addr netip.AddrPort) {
			dropped <- droppedPacket{data: append([]byte(nil), data...), addr: addr}
		},
	})
	require.NoError(t, err)
	defer func() {
		_ = mux.Close()
		_ = udpConn.Close()
	}()

	remote, err := net.ListenUDP(udp4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = remote.Close() }()

	payload := []byte("unroutable packet")
	_, err = remote.WriteToUDP(payload, mux.LocalAddr().(*net.UDPAddr)) //nolint:forcetypeassert
	require.NoError(t, err)

	select {
	case packet := <-dropped:
		require.Equal(t, payload, packet.data)
		require.Equal(t, remote.LocalAddr().(*net.UDPAddr).AddrPort(), packet.addr) //nolint:forcetypeassert
	case <-time.After(time.Second):
		require.FailNow(t, "OnUnhandledPacket was not called")
	}
}

func testMuxConnection(t *testing.T, udpMux *UDPMuxDefault, networkNet transport.Net, testCase udpMuxTestCase, ufrag string) {
	t.Helper()

	pktConn, err := udpMux.GetConn(ufrag, udpMux.LocalAddr())
	require.NoError(t, err, "error retrieving muxed connection for ufrag")
	defer func() {
		_ = pktConn.Close()
	}()

	addr, ok := pktConn.LocalAddr().(*net.UDPAddr)
	require.True(t, ok, "pktConn.LocalAddr() is not a net.UDPAddr")
	addr = &net.UDPAddr{IP: testCase.connectIP, Port: addr.Port}
	remoteConn, err := networkNet.DialUDP(testCase.network, &net.UDPAddr{IP: testCase.connectIP}, addr)
	require.NoError(t, err, "error dialing test UDP connection")
	defer remoteConn.Close() //nolint:errcheck

	testMuxConnectionPair(t, pktConn, remoteConn, ufrag)
}

func testMuxConnectionPair(t *testing.T, pktConn net.PacketConn, remoteConn transport.UDPConn, ufrag string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	require.NoError(t, pktConn.SetReadDeadline(deadline))
	require.NoError(t, remoteConn.SetReadDeadline(deadline))

	// Write out to establish connection
	msg := stun.New()
	msg.Type = stun.MessageType{Method: stun.MethodBinding, Class: stun.ClassRequest}
	msg.Add(stun.AttrUsername, []byte(ufrag+":otherufrag"))
	msg.Encode()
	_, err := pktConn.WriteTo(msg.Raw, remoteConn.LocalAddr())
	require.NoError(t, err)

	// Ensure received
	buf := make([]byte, receiveMTU)
	n, err := remoteConn.Read(buf)
	require.NoError(t, err)
	require.Equal(t, msg.Raw, buf[:n])

	// Complete each round trip before sending the next packet..
	targetSize := 1 * 1024 * 1024
	readBuf := make([]byte, receiveMTU)

	sequence := 0
	for written := 0; written < targetSize; {
		buf := make([]byte, receiveMTU)
		// Byte 0-4: sequence
		// Bytes 4-36: sha256 checksum
		// Bytes2 36-mtu: random data
		_, err := rand.Read(buf[36:])
		require.NoError(t, err)
		h := sha256.Sum256(buf[36:])
		copy(buf[4:36], h[:])
		binary.LittleEndian.PutUint32(buf[0:4], uint32(sequence)) //nolint:gosec // G115

		_, err = remoteConn.Write(buf)
		require.NoError(t, err)

		n, _, err := pktConn.ReadFrom(readBuf)
		require.NoError(t, err)
		require.Equal(t, receiveMTU, n)
		verifyPacket(t, readBuf[:n], uint32(sequence)) //nolint:gosec // G115

		_, err = pktConn.WriteTo(readBuf[:n], remoteConn.LocalAddr())
		require.NoError(t, err)

		n, err = remoteConn.Read(readBuf)
		require.NoError(t, err)
		require.Equal(t, receiveMTU, n)
		verifyPacket(t, readBuf[:n], uint32(sequence)) //nolint:gosec // G115

		written += len(buf)
		sequence++
	}
}

func verifyPacket(t *testing.T, b []byte, nextSeq uint32) {
	t.Helper()

	readSeq := binary.LittleEndian.Uint32(b[0:4])
	require.Equal(t, nextSeq, readSeq)
	h := sha256.Sum256(b[36:])
	require.Equal(t, h[:], b[4:36])
}

func TestUDPMux_Agent_Restart(t *testing.T) {
	oneSecond := time.Second
	connA, connB := pipe(t, []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond)})
	defer closePipe(t, connA, connB)

	aNotifier, aConnected := onConnected()
	require.NoError(t, connA.agent.OnConnectionStateChange(aNotifier))

	bNotifier, bConnected := onConnected()
	require.NoError(t, connB.agent.OnConnectionStateChange(bNotifier))

	// Restart with new credentials and re-signal.
	restart := []GatherOption{WithLocalCredentials("", "")}
	gatherAndExchangeCandidates(t, connA.agent, connB.agent, restart, restart)
	ufragA, pwdA, err := connA.agent.GetLocalUserCredentials()
	require.NoError(t, err)
	ufragB, pwdB, err := connB.agent.GetLocalUserCredentials()
	require.NoError(t, err)

	require.NoError(t, connA.agent.SetRemoteCredentials(ufragB, pwdB))
	require.NoError(t, connB.agent.SetRemoteCredentials(ufragA, pwdA))

	// Wait until both have gone back to connected
	<-aConnected
	<-bConnected
}

func secondTestMuxedConn(t *testing.T, capBytes int) *udpMuxedConn {
	t.Helper()

	pool := &sync.Pool{
		New: func() any {
			return &bufferHolder{buf: make([]byte, capBytes)}
		},
	}
	params := &udpMuxedConnParams{BufferPool: pool, LocalAddr: &net.UDPAddr{IP: net.IPv4zero, Port: 0}}

	return newUDPMuxedConn(params)
}

func TestUDPMuxedConn_ReadFrom(t *testing.T) {
	conn := secondTestMuxedConn(t, 1500)
	remote := &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 5678}
	remoteAddrPort := remote.AddrPort()
	payload := []byte("this is a payload of length 29!")

	require.NoError(t, conn.writePacket(payload, remoteAddrPort, remote))

	// read with too small of a buffer -> expect io.ErrShortBuffer, n=0, rAddr=nil
	small := make([]byte, 8)
	n, raddr, err := conn.ReadFrom(small)
	require.ErrorIs(t, err, io.ErrShortBuffer)
	require.Equal(t, 0, n)
	require.Nil(t, raddr)

	// try again with sufficient buffer
	require.NoError(t, conn.writePacket(payload, remoteAddrPort, remote))
	dst := make([]byte, len(payload))
	n, raddr, err = conn.ReadFrom(dst)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Equal(t, payload, dst[:n])

	// rAddr should be what was set on the packet.
	require.NotNil(t, raddr)
	require.Same(t, remote, raddr)
}

func TestUDPMuxedConn_ReadFrom_EOFAfterClose(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	// close with empty queue -> immediate EOF branch inside ReadFrom.
	require.NoError(t, conn.Close())

	buf := make([]byte, 16)
	n, raddr, err := conn.ReadFrom(buf)
	require.Equal(t, 0, n)
	require.Nil(t, raddr)
	require.ErrorIs(t, err, io.EOF)
}

func TestUDPMuxedConn_ReadFrom_WaitingThenClosedEOF(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	errCh := make(chan error, 1)
	go func() {
		// empty queue sets state to waiting and block on notify/closedChan.
		_, _, err := conn.ReadFrom(make([]byte, 16))
		errCh <- err
	}()

	// let goroutine enter Waiting state.
	time.Sleep(10 * time.Millisecond)

	require.NoError(t, conn.Close())

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(1 * time.Second):
		require.Fail(t, "timeout waiting for ReadFrom to return after Close")
	}
}

func TestUDPMuxedConn_TwoReadersWokenByTwoWrites(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(time.Second * 10).Stop()

	conn := secondTestMuxedConn(t, 1500)
	remote := netip.AddrPortFrom(netip.AddrFrom4([4]byte{1, 2, 3, 4}), 5678)

	type readResult struct {
		data []byte
		err  error
	}
	results := make(chan readResult, 2)
	read := func() {
		buf := make([]byte, 1500)
		n, _, err := conn.ReadFrom(buf)
		results <- readResult{data: append([]byte(nil), buf[:n]...), err: err}
	}
	go read()
	go read()

	// Both readers must be parked before we write.
	require.Eventually(t, func() bool {
		return conn.readWaiting.Load() == 2
	}, 2*time.Second, time.Millisecond, "both readers must block on the empty queue")

	// First write wakes exactly one reader, which drains the single packet.
	require.NoError(t, conn.writePacket([]byte("p1"), remote, nil))
	first := <-results
	require.NoError(t, first.err)
	require.Equal(t, []byte("p1"), first.data)

	// The other reader is still parked; the first has decremented on unpark.
	require.Eventually(t, func() bool {
		return conn.readWaiting.Load() == 1
	}, 2*time.Second, time.Millisecond, "the second reader must still be parked")

	// Second write wakes the remaining reader.
	require.NoError(t, conn.writePacket([]byte("p2"), remote, nil))
	second := <-results
	require.NoError(t, second.err)
	require.Equal(t, []byte("p2"), second.data)

	// Both readers returned and the counter is balanced.
	require.Equal(t, int32(0), conn.readWaiting.Load(), "readWaiting must be 0 after both readers are woken")
}

func TestUDPMuxedConn_WriteTo_ClosedPipe(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)
	require.NoError(t, conn.Close())

	n, err := conn.WriteTo([]byte("x"), &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 1234})
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

// non-*net.UDPAddr that still satisfies net.Addr.
type notUDPAddr struct{}

func (notUDPAddr) Network() string { return "udp" }
func (notUDPAddr) String() string  { return "not-a-udp-addr" }

func TestUDPMuxedConn_WriteTo_BadAddrType(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	n, err := conn.WriteTo([]byte("x"), notUDPAddr{})
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, errFailedToCastUDPAddr)
}

// uses invalid IP length so address validation returns an error.
func TestUDPMuxedConn_WriteTo_InvalidIP(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	invalidIP := net.IP{1} // len=1 -> invalid
	raddr := &net.UDPAddr{IP: invalidIP, Port: 1234}

	n, err := conn.WriteTo([]byte("x"), raddr)
	require.Equal(t, 0, n)
	require.Error(t, err)
}

func TestUDPMuxedConn_WriteTo_InvalidPort(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	raddr := &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: -1}
	n, err := conn.WriteTo([]byte("x"), raddr)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, ErrPort)

	raddr = &net.UDPAddr{IP: net.IPv4(1, 2, 3, 4), Port: 0x10000}
	n, err = conn.WriteTo([]byte("x"), raddr)
	require.Equal(t, 0, n)
	require.ErrorIs(t, err, ErrPort)
}

func TestUDPMuxedConn_SetDeadlines(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	// While open
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(250*time.Millisecond)))

	// After close
	require.NoError(t, conn.Close())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(250*time.Millisecond)))
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(250*time.Millisecond)))
}

func TestUDPMuxedConn_removeAddress(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)

	mk := func(ip string, port uint16) netip.AddrPort {
		return canonicalAddrPort(netip.AddrPortFrom(netip.MustParseAddr(ip), port))
	}

	a1 := mk("1.1.1.1", 1000)
	a2 := mk("2.2.2.2", 2000)
	a3 := mk("3.3.3.3", 3000)
	a4 := mk("9.9.9.9", 9000) // non-existent in lists below

	t.Run("remove-existing-middle", func(t *testing.T) {
		// true for a1/a3, false for a2
		conn.addresses = []netip.AddrPort{a1, a2, a3}
		conn.removeAddress(a2)
		got := conn.getAddresses()
		require.Equal(t, []netip.AddrPort{a1, a3}, got)
	})

	t.Run("remove-non-existing", func(t *testing.T) {
		// only true (no matches)
		conn.addresses = []netip.AddrPort{a1, a3}
		conn.removeAddress(a4)
		got := conn.getAddresses()
		require.Equal(t, []netip.AddrPort{a1, a3}, got)
	})

	t.Run("remove-duplicates-all", func(t *testing.T) {
		// all occurrences are removed (false twice)
		conn.addresses = []netip.AddrPort{a1, a1, a2}
		conn.removeAddress(a1)
		got := conn.getAddresses()
		require.Equal(t, []netip.AddrPort{a2}, got)
	})

	t.Run("remove-from-empty", func(t *testing.T) {
		// no iters loop, no panic + remain empty
		conn.addresses = nil
		conn.removeAddress(a1)
		got := conn.getAddresses()
		require.Empty(t, got)
	})
}

func TestUDPMuxedConn_writePacket_ShortBuffer(t *testing.T) {
	conn := secondTestMuxedConn(t, 8) // pool buf cap=8
	addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{1, 2, 3, 4}), 9999)

	err := conn.writePacket(make([]byte, 16), addr, nil) // len=16 > cap=8
	require.ErrorIs(t, err, io.ErrShortBuffer)

	require.Nil(t, conn.bufHead)
	require.Nil(t, conn.bufTail)
}

func TestUDPMuxedConn_writePacket_ClosedState(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)
	addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{5, 6, 7, 8}), 1234)

	// closed state before write
	conn.mu.Lock()
	conn.closed = true
	conn.mu.Unlock()

	err := conn.writePacket([]byte{1, 2, 3}, addr, nil) // fits in cap
	require.ErrorIs(t, err, io.ErrClosedPipe)

	// queue unchanged
	require.Nil(t, conn.bufHead)
	require.Nil(t, conn.bufTail)
}

func TestUDPMuxedConn_writePacket_NotifyDefaultBranch(t *testing.T) {
	conn := secondTestMuxedConn(t, 64)
	addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{9, 9, 9, 9}), 4242)

	// fill notify channel so send would block
	conn.notify <- struct{}{}

	// mark a reader as parked so writePacket attempts the (now blocked) notify
	conn.readWaiting.Store(1)

	// write should take default branch
	err := conn.writePacket([]byte("hello"), addr, nil)
	require.NoError(t, err)

	// packet enqueued
	require.NotNil(t, conn.bufHead)
	require.NotNil(t, conn.bufTail)

	// channel still full => no send happened (default path executed)
	require.Equal(t, 1, len(conn.notify))
}

func TestNewUDPMuxDefault_LocalAddrNotUDPAddr(t *testing.T) {
	defer test.CheckRoutines(t)()

	c1, c2 := net.Pipe()
	defer func() { _ = c2.Close() }()

	pc := &fakenet.PacketConn{Conn: c1}

	mux, err := NewUDPMuxDefault(UDPMuxParams{Logger: logging.NewDefaultLoggerFactory().NewLogger("ice"), UDPConn: pc})
	require.NoError(t, err)
	require.NotNil(t, mux)

	defer func() { _ = mux.Close() }()

	addrs := mux.GetListenAddresses()
	require.Len(t, addrs, 1)
	require.Equal(t, pc.LocalAddr().String(), addrs[0].String())
}

func TestUDPMuxDefault_GetConn_InvalidAddress(t *testing.T) {
	defer test.CheckRoutines(t)()

	connA, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	udpMux, err := NewUDPMuxDefault(UDPMuxParams{Logger: nil, UDPConn: connA})
	require.NoError(t, err)
	defer func() {
		_ = udpMux.Close()
		_ = connA.Close()
	}()

	connB, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = connB.Close() }()

	pc, gerr := udpMux.GetConn("some-ufrag", connB.LocalAddr())
	require.Nil(t, pc)
	require.ErrorIs(t, gerr, errInvalidAddress)
}

func TestUDPMuxDefault_registerConnForAddress_ClosedMuxEarlyReturn(t *testing.T) {
	defer test.CheckRoutines(t)()

	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	udpMux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udp})
	require.NoError(t, err)

	require.NoError(t, udpMux.Close())
	_ = udp.Close()

	conn := secondTestMuxedConn(t, 64)
	addr := canonicalAddrPort(netip.AddrPortFrom(netip.MustParseAddr("1.2.3.4"), 9999))

	before := len(udpMux.addressMap)
	udpMux.registerConnForAddress(conn, addr)
	after := len(udpMux.addressMap)

	require.Equal(t, before, after)
	_, exists := udpMux.addressMap[addr]
	require.False(t, exists)
}

func TestUDPMuxDefault_registerConnForAddress_ReplacesExisting(t *testing.T) {
	defer test.CheckRoutines(t)()

	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	udpMux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udp})
	require.NoError(t, err)
	defer func() {
		_ = udpMux.Close()
		_ = udp.Close()
	}()

	ipAddr := canonicalAddrPort(netip.AddrPortFrom(netip.MustParseAddr("5.6.7.8"), 12345))

	existing := secondTestMuxedConn(t, 64)
	existing.addresses = []netip.AddrPort{ipAddr}
	udpMux.addressMapMu.Lock()
	udpMux.addressMap[ipAddr] = existing
	udpMux.addressMapMu.Unlock()

	// new conn should replace existing mapping and cause removeAddress on the old one.
	newConn := secondTestMuxedConn(t, 64)
	udpMux.registerConnForAddress(newConn, ipAddr)

	// map should now point to newConn.
	udpMux.addressMapMu.RLock()
	mapped := udpMux.addressMap[ipAddr]
	udpMux.addressMapMu.RUnlock()
	require.Equal(t, newConn, mapped)

	// old conn should have ipAddr removed from its addresses.
	require.False(t, existing.containsAddress(ipAddr), "old conn should have removed the address backref")
}

type blockingDeadlinePacketConn struct {
	local     *net.UDPAddr
	closed    chan struct{}
	closeOnce sync.Once

	firstWriteStarted  chan struct{}
	firstWriteOnce     sync.Once
	allowFirstReturn   chan struct{}
	secondWriteStarted chan struct{}
	secondWriteOnce    sync.Once

	deadlineSet         chan struct{}
	deadlineSetOnce     sync.Once
	deadlineCleared     chan struct{}
	deadlineClearedOnce sync.Once

	mu              sync.Mutex
	writeCalls      int
	writeDeadline   time.Time
	deadlineIsArmed bool
}

func newBlockingDeadlinePacketConn() *blockingDeadlinePacketConn {
	return &blockingDeadlinePacketConn{
		local:              &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
		closed:             make(chan struct{}),
		firstWriteStarted:  make(chan struct{}),
		allowFirstReturn:   make(chan struct{}),
		secondWriteStarted: make(chan struct{}),
		deadlineSet:        make(chan struct{}),
		deadlineCleared:    make(chan struct{}),
	}
}

func (b *blockingDeadlinePacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-b.closed

	return 0, nil, io.EOF
}

func (b *blockingDeadlinePacketConn) WriteTo(payload []byte, _ net.Addr) (int, error) {
	b.mu.Lock()
	b.writeCalls++
	call := b.writeCalls
	deadlineIsArmed := b.deadlineIsArmed
	b.mu.Unlock()

	if call == 1 {
		b.firstWriteOnce.Do(func() {
			close(b.firstWriteStarted)
		})
		<-b.deadlineSet
		<-b.allowFirstReturn

		return 0, os.ErrDeadlineExceeded
	}

	b.secondWriteOnce.Do(func() {
		close(b.secondWriteStarted)
	})
	if deadlineIsArmed {
		return 0, os.ErrDeadlineExceeded
	}

	return len(payload), nil
}

func (b *blockingDeadlinePacketConn) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
	})

	return nil
}

func (b *blockingDeadlinePacketConn) LocalAddr() net.Addr {
	return b.local
}

func (b *blockingDeadlinePacketConn) SetDeadline(t time.Time) error {
	return b.SetWriteDeadline(t)
}

func (b *blockingDeadlinePacketConn) SetReadDeadline(time.Time) error {
	return nil
}

func (b *blockingDeadlinePacketConn) SetWriteDeadline(t time.Time) error {
	b.mu.Lock()
	b.writeDeadline = t
	b.deadlineIsArmed = !t.IsZero()
	b.mu.Unlock()

	if t.IsZero() {
		b.deadlineClearedOnce.Do(func() {
			close(b.deadlineCleared)
		})
	} else {
		b.deadlineSetOnce.Do(func() {
			close(b.deadlineSet)
		})
	}

	return nil
}

func TestUDPMuxDefault_abortWriteBlocksNewWritesUntilDeadlineCleared(t *testing.T) {
	defer test.CheckRoutines(t)()

	pc := newBlockingDeadlinePacketConn()
	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NoError(t, err)
	defer func() {
		_ = mux.Close()
	}()

	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}
	firstErr := make(chan error, 1)
	go func() {
		_, err := mux.writeTo([]byte("first"), remote)
		firstErr <- err
	}()

	select {
	case <-pc.firstWriteStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for first write")
	}

	require.NoError(t, mux.abortWrite())

	secondResult := make(chan struct {
		n   int
		err error
	}, 1)
	go func() {
		n, err := mux.writeTo([]byte("second"), remote)
		secondResult <- struct {
			n   int
			err error
		}{n: n, err: err}
	}()

	select {
	case <-pc.secondWriteStarted:
		require.FailNow(t, "second write reached UDPConn before the abort deadline was cleared")
	case <-time.After(50 * time.Millisecond):
	}

	close(pc.allowFirstReturn)
	require.ErrorIs(t, <-firstErr, os.ErrDeadlineExceeded)

	select {
	case <-pc.deadlineCleared:
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for write deadline to clear")
	}

	result := <-secondResult
	require.NoError(t, result.err)
	require.Equal(t, len("second"), result.n)
}

func stunWithLen(l uint16) []byte {
	m := stun.New()
	m.Type = stun.MessageType{Method: stun.MethodBinding, Class: stun.ClassRequest}
	m.Encode()
	out := append([]byte{}, m.Raw...)
	out[2] = byte(l >> 8)
	out[3] = byte(l & 0xff)

	return out
}

type scriptedUDPPC struct {
	local *net.UDPAddr
	seq   []struct {
		data []byte
		addr net.Addr
		err  error
	}
	i         int
	readCount atomic.Int32
}

func (s *scriptedUDPPC) ReadFrom(p []byte) (int, net.Addr, error) {
	s.readCount.Add(1)
	if s.i >= len(s.seq) {
		return 0, s.local, errIoEOF
	}
	step := s.seq[s.i]
	s.i++
	if step.err != nil {
		return 0, step.addr, step.err
	}
	n := copy(p, step.data)

	return n, step.addr, nil
}
func (s *scriptedUDPPC) WriteTo([]byte, net.Addr) (int, error) { return 0, nil }
func (s *scriptedUDPPC) Close() error                          { return nil }
func (s *scriptedUDPPC) LocalAddr() net.Addr                   { return s.local }
func (s *scriptedUDPPC) SetDeadline(time.Time) error           { return nil }
func (s *scriptedUDPPC) SetReadDeadline(time.Time) error       { return nil }
func (s *scriptedUDPPC) SetWriteDeadline(time.Time) error      { return nil }

var errIoEOF = errors.New("EOF")

func TestUDPMux_connWorker_AddrNotUDP(t *testing.T) {
	defer test.CheckRoutines(t)()

	c1, c2 := net.Pipe()
	defer func() {
		_ = c2.Close()
	}()

	pc := &fakenet.PacketConn{Conn: c1}
	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NoError(t, err)
	require.NotNil(t, mux)
	defer func() {
		_ = mux.Close()
	}()

	_, _ = c2.Write([]byte("frame"))
	_ = c2.Close()
}

func TestUDPMux_connWorker_ReadError_Timeout(t *testing.T) {
	defer test.CheckRoutines(t)()

	c1, c2 := net.Pipe()
	pc := &fakenet.PacketConn{Conn: c1}
	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NoError(t, err)
	require.NotNil(t, mux)

	_ = pc.SetReadDeadline(time.Unix(0, 0))

	_ = c2.Close()
	_ = mux.Close()
}

func TestUDPMux_connWorker_InvalidSrcIP(t *testing.T) {
	defer test.CheckRoutines(t)()

	badIP := net.IP{1}
	remote := &net.UDPAddr{IP: badIP, Port: 9999}
	pc := &scriptedUDPPC{
		local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7000},
		seq: []struct {
			data []byte
			addr net.Addr
			err  error
		}{
			{data: []byte{1}, addr: remote, err: nil},
		},
	}
	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NoError(t, err)
	require.NotNil(t, mux)
	defer func() { _ = mux.Close() }()

	require.Eventually(t, mux.IsClosed, time.Second, time.Millisecond)
	require.Equal(t, int32(1), pc.readCount.Load(), "invalid source must stop the worker")
}

func TestUDPMux_connWorker_STUNDecodeError(t *testing.T) {
	defer test.CheckRoutines(t)()

	remote := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 5678}
	pc := &scriptedUDPPC{
		local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7001},
		seq: []struct {
			data []byte
			addr net.Addr
			err  error
		}{
			// bad STUN length -> Decode() error -> Warnf + continue
			{data: stunWithLen(4), addr: remote, err: nil},
			{data: nil, addr: remote, err: errIoEOF}, // exit loop
		},
	}
	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NoError(t, err)
	require.NotNil(t, mux)
	_ = mux.Close()
}

func TestUDPMux_connWorker_STUNNoUsername(t *testing.T) {
	defer test.CheckRoutines(t)()

	msg := stun.New()
	msg.Type = stun.MessageType{Method: stun.MethodBinding, Class: stun.ClassRequest}
	msg.Encode() // valid STUN + no USERNAME

	remote := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 3), Port: 5679}
	pc := &scriptedUDPPC{
		local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7002},
		seq: []struct {
			data []byte
			addr net.Addr
			err  error
		}{
			{data: append([]byte{}, msg.Raw...), addr: remote, err: nil}, // Get(USERNAME) fails
			{data: nil, addr: remote, err: errIoEOF},                     // exit loop
		},
	}
	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NoError(t, err)
	require.NotNil(t, mux)
	_ = mux.Close()
}

func TestUDPMux_connWorker_WritePacketError(t *testing.T) {
	defer test.CheckRoutines(t)()

	remote := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 5555}

	pc := &scriptedUDPPC{
		local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7003},
		seq: []struct {
			data []byte
			addr net.Addr
			err  error
		}{
			{data: []byte("0123456789ABCDEF"), addr: remote, err: nil},
			{data: nil, addr: remote, err: errIoEOF}, // exit loop
		},
	}
	mux := newUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	require.NotNil(t, mux)
	defer func() {
		_ = mux.Close()
	}()

	// shrink pool to force io.ErrShortBuffer in writePacket
	shortBufferUsed := false
	mux.bufferPool = &sync.Pool{New: func() any {
		shortBufferUsed = true

		return newBufferHolder(8)
	}}

	// make connWorker route to new conn.
	c, err := mux.GetConn("ufragX", mux.LocalAddr())
	require.NoError(t, err)
	defer func() {
		_ = c.Close()
	}()

	muxedConn, ok := mux.getConn("ufragX", false)
	require.True(t, ok)
	mux.registerConnForAddress(muxedConn, canonicalAddrPort(remote.AddrPort()))
	mux.connWorker()
	require.True(t, shortBufferUsed, "worker must attempt to buffer the routed packet")
}

// Two GetConn calls with the same ufrag/network must return distinct wrappers
// backed by one underlying udpMuxedConn. Closing one wrapper leaves the
// underlying alive; closing both releases it.
func TestUDPMux_GetConn_SharedRefcount(t *testing.T) {
	defer test.CheckRoutines(t)()

	udpConn, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = udpConn.Close() }()

	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udpConn})
	require.NoError(t, err)
	defer func() { _ = mux.Close() }()

	addr := mux.LocalAddr()
	connA, err := mux.GetConn("shared-ufrag", addr)
	require.NoError(t, err)
	connB, err := mux.GetConn("shared-ufrag", addr)
	require.NoError(t, err)

	wrapperA, ok := connA.(*sharedAddrPortConn)
	require.True(t, ok, "GetConn must return *sharedAddrPortConn")
	wrapperB, ok := connB.(*sharedAddrPortConn)
	require.True(t, ok)
	require.NotSame(t, wrapperA, wrapperB, "each call must produce its own wrapper")
	require.Same(t, wrapperA.underlying, wrapperB.underlying, "wrappers must share one underlying udpMuxedConn")

	underlying, ok := wrapperA.underlying.(*udpMuxedConn)
	require.True(t, ok)
	require.Equal(t, int32(2), underlying.refs.Load())

	require.NoError(t, connA.Close())
	require.Equal(t, int32(1), underlying.refs.Load())
	require.False(t, underlying.isClosed(), "underlying must stay open while a wrapper holds a reference")

	require.NoError(t, connB.Close())
	require.Equal(t, int32(0), underlying.refs.Load())
	select {
	case <-underlying.CloseChannel():
	case <-time.After(time.Second):
		require.FailNow(t, "underlying must close when the last wrapper is released")
	}
}

func TestUDPMuxedConnWriteDeadlineAbortsBlockedWrite(t *testing.T) {
	defer test.CheckRoutines(t)()

	pc := newBlockingDeadlinePacketConn()
	mux := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
	defer func() {
		_ = mux.Close()
	}()

	conn, err := mux.GetConn("ufrag", pc.LocalAddr())
	require.NoError(t, err)
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(10*time.Millisecond)))

	result := make(chan error, 1)
	go func() {
		_, writeErr := conn.WriteTo([]byte("packet"), pc.LocalAddr())
		result <- writeErr
	}()

	select {
	case <-pc.firstWriteStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for write to start")
	}

	select {
	case <-pc.deadlineSet:
		close(pc.allowFirstReturn)
	case <-time.After(6 * time.Second):
		require.FailNow(t, "write deadline did not reach UDP mux socket")
	}

	select {
	case err = <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(time.Second):
		require.FailNow(t, "blocked UDP mux write did not return after deadline")
	}
}

// TestUDPMux_AddrPortReadWrite exercises the netip.AddrPort read/write path
// through the mux: writes register the remote address and reads report the
// packet source without materializing a net.Addr.
func TestUDPMux_AddrPortReadWrite(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(10 * time.Second).Stop()

	udpConn, err := net.ListenUDP(udp4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udpConn})
	require.NoError(t, err)
	defer func() {
		_ = mux.Close()
		_ = udpConn.Close()
	}()

	pc, err := mux.GetConn("ufrag-addrport", mux.LocalAddr())
	require.NoError(t, err)
	defer func() { _ = pc.Close() }()

	conn, ok := pc.(*sharedAddrPortConn)
	require.True(t, ok, "GetConn must expose AddrPort writes when the socket supports them")

	remote, err := net.ListenUDP(udp4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = remote.Close() }()

	remoteAddr, ok := remote.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)

	// The remote deliberately uses ordinary UDP methods; only the mux side is
	// exercising the netip.AddrPort variants. Writing also registers the remote
	// address so subsequent non-STUN packets from it route back to this conn.
	payload := []byte("addrport payload")
	n, err := conn.WriteToAddrPort(payload, remoteAddr.AddrPort())
	require.NoError(t, err)
	require.Equal(t, len(payload), n)

	buf := make([]byte, receiveMTU)
	n, _, err = remote.ReadFromUDP(buf)
	require.NoError(t, err)
	require.Equal(t, payload, buf[:n])

	muxAddr, ok := mux.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)

	reply := []byte("addrport reply")
	_, err = remote.WriteToUDP(reply, muxAddr)
	require.NoError(t, err)

	// The registration above lets the mux route the reply to this logical conn.
	n, src, err := conn.ReadFromAddrPort(buf)
	require.NoError(t, err)
	require.Equal(t, reply, buf[:n])
	require.Equal(t, remoteAddr.AddrPort(), src)
}

// TestUDPMuxGetConnAddrPortCapability verifies that the mux only exposes
// netip.AddrPort I/O when the underlying connection supports both methods.
func TestUDPMuxGetConnAddrPortCapability(t *testing.T) {
	defer test.CheckRoutines(t)()

	t.Run("standard-only conn", func(t *testing.T) {
		udpConn, err := net.ListenUDP(udp4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		pc := &embeddingUDPConnWrapper{UDPConn: udpConn}
		mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: pc})
		require.NoError(t, err)
		defer func() { _ = mux.Close() }()

		conn, err := mux.GetConn("ufrag", mux.LocalAddr())
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()

		_, isAddrPortWrapper := conn.(*sharedAddrPortConn)
		require.False(t, isAddrPortWrapper, "standard-only conn must not get the AddrPort wrapper")
		_, supportsAddrPort := conn.(AddrPortReaderWriter)
		require.False(t, supportsAddrPort, "standard-only conn must not advertise AddrPort I/O")
	})

	t.Run("UDPConn supports AddrPort I/O", func(t *testing.T) {
		udpConn, err := net.ListenUDP(udp4, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udpConn})
		require.NoError(t, err)
		defer func() {
			_ = mux.Close()
			_ = udpConn.Close()
		}()

		conn, err := mux.GetConn("ufrag", mux.LocalAddr())
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()

		_, isAddrPortWrapper := conn.(*sharedAddrPortConn)
		require.True(t, isAddrPortWrapper, "AddrPort-capable socket must get the specialized wrapper")
		_, supportsAddrPort := conn.(AddrPortReaderWriter)
		require.True(t, supportsAddrPort, "wrapper must advertise AddrPort I/O")
	})
}

type mutableNet struct {
	transport.Net
	mu     sync.Mutex
	ifaces []*transport.Interface
}

func (m *mutableNet) Interfaces() ([]*transport.Interface, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.ifaces, nil
}

func (m *mutableNet) setInterfaces(ifaces []*transport.Interface) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ifaces = ifaces
}

// Verify that that GetListenAddresses is able to reflect interface changes.
func TestUDPMuxDefault_GetListenAddresses_ReflectsInterfaceChanges(t *testing.T) {
	defer test.CheckRoutines(t)()

	conn, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4zero})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	wantPort := udpAddr.Port

	makeIface := func(name string, ip net.IP) *transport.Interface {
		ifc := transport.NewInterface(net.Interface{Index: 1, MTU: 1500, Name: name, Flags: net.FlagUp | net.FlagMulticast})
		ifc.AddAddress(&net.IPNet{IP: ip, Mask: net.CIDRMask(24, 32)})

		return ifc
	}

	ip1 := net.IPv4(10, 0, 0, 1).To4()
	mn := &mutableNet{ifaces: []*transport.Interface{makeIface("eth0", ip1)}}

	mux, err := NewUDPMuxDefault(UDPMuxParams{Logger: nil, UDPConn: conn, Net: mn})
	require.NoError(t, err)
	require.NotNil(t, mux)
	defer func() { _ = mux.Close() }()

	// first call: should expose ip1.
	addrs := mux.GetListenAddresses()
	require.Len(t, addrs, 1, "expected exactly one listen address for the initial interface")
	ua, ok := addrs[0].(*net.UDPAddr)
	require.True(t, ok)
	require.Equal(t, wantPort, ua.Port)
	require.True(t, ua.IP.Equal(ip1), "expected %s, got %s", ip1, ua.IP)

	// simulate a network change: replace ip1 with ip2.
	ip2 := net.IPv4(10, 0, 0, 2).To4()
	mn.setInterfaces([]*transport.Interface{makeIface("eth1", ip2)})

	// second call: must reflect the new interface without requiring a restart.
	addrs = mux.GetListenAddresses()
	require.Len(t, addrs, 1, "expected exactly one listen address after interface change")
	ua, ok = addrs[0].(*net.UDPAddr)
	require.True(t, ok)
	require.Equal(t, wantPort, ua.Port)
	require.True(t, ua.IP.Equal(ip2), "GetListenAddresses must not cache: expected %s, got %s", ip2, ua.IP)
}

func TestNewUDPMuxDefault_UnspecifiedAddr_AutoInitNet(t *testing.T) {
	defer test.CheckRoutines(t)()

	conn, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4zero})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	mux, err := NewUDPMuxDefault(UDPMuxParams{Logger: nil, UDPConn: conn, Net: nil})
	require.NoError(t, err)
	require.NotNil(t, mux)
	defer func() { _ = mux.Close() }()

	addrs := mux.GetListenAddresses()
	require.GreaterOrEqual(t, len(addrs), 1, "should list at least one local listen address")

	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	require.True(t, ok, "LocalAddr is not *net.UDPAddr")
	wantPort := udpAddr.Port

	for _, a := range addrs {
		ua, ok := a.(*net.UDPAddr)
		require.True(t, ok, "returned listen address must be *net.UDPAddr")
		require.Equal(t, wantPort, ua.Port, "listen addresses should reuse the same UDP port")
	}
}

func gatherSharedUDPMuxAgents(t *testing.T, rule AddressRewriteRule, option AgentOption) (*Agent, *Agent) {
	t.Helper()
	network, err := determineNetworkType(udp, netip.MustParseAddr(rule.Local))
	require.NoError(t, err)
	muxNet, peerNet, stop := newUDPMuxTestVNet(t, rule.Local)
	t.Cleanup(stop)
	mux, err := NewMultiUDPMuxFromPort(7778, UDPMuxFromPortWithNet(muxNet), UDPMuxFromPortWithNetworks(network))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mux.Close()) })

	server, err := NewAgent(option, WithNet(muxNet), WithUDPMux(mux), WithMulticastDNSMode(MulticastDNSModeDisabled), WithAddressRewriteRules(rule))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, server.Close()) })
	client, err := NewAgent(WithNet(peerNet), WithMulticastDNSMode(MulticastDNSModeDisabled), WithCheckInterval(10*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	opts := []GatherOption{WithNetworkTypes([]NetworkType{network}), WithCandidateTypes([]CandidateType{CandidateTypeHost})}
	gatherAndExchangeCandidates(t, server, client, opts, opts)

	return server, client
}

func TestUDPMuxSharedCandidatePacketOrder(t *testing.T) {
	t.Cleanup(test.CheckRoutines(t))
	defer test.TimeOut(10 * time.Second).Stop()
	rule := AddressRewriteRule{Local: udpMuxTestIP1, External: []string{udpMuxTestIP2}, Mode: AddressRewriteAppend}
	server, client := gatherSharedUDPMuxAgents(t, rule, WithRenomination(DefaultNominationValueGenerator()))
	testSharedMuxPacketOrder(t, server, client)
}

func renominateMuxAlias(t *testing.T, server *Agent) (reader, alias Candidate) {
	t.Helper()
	locals, err := server.GetLocalCandidates()
	require.NoError(t, err)
	require.Len(t, locals, 2)
	initial := server.getSelectedPair()
	require.NotNil(t, initial)
	require.Equal(t, locals[0].ID(), initial.Local.ID())
	require.NoError(t, server.RenominateCandidate(locals[1], initial.Remote))

	return locals[0], locals[1]
}

func testSharedMuxPacketOrder(t *testing.T, server, client *Agent) {
	t.Helper()
	sender, receiver := connectGathered(t, client, server)
	require.NoError(t, receiver.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, test.Stress(sender, receiver, test.Options{MsgSize: 4, MsgCount: 1000}))

	// Closing the original reader must leave the selected alias usable in both directions.
	reader, alias := renominateMuxAlias(t, server)
	require.Eventually(t, func() bool {
		selected, ok := server.GetSelectedCandidatePairStats()

		return ok && selected.LocalCandidateID == alias.ID()
	}, time.Second, 10*time.Millisecond)
	require.NoError(t, reader.close())
	require.NoError(t, sender.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, test.StressDuplex(sender, receiver, test.Options{MsgSize: 4, MsgCount: 1}))
}

func TestUDPMuxSharedCandidateMixedFamilies(t *testing.T) {
	const ipv6 = "2001:db8::1"
	for local, alias := range map[string]string{udpMuxTestIP1: ipv6, ipv6: udpMuxTestIP1} {
		t.Run(local, func(t *testing.T) {
			t.Cleanup(test.CheckRoutines(t))
			defer test.TimeOut(10 * time.Second).Stop()
			rule := AddressRewriteRule{Local: local, External: []string{alias, local}}
			server, client := gatherSharedUDPMuxAgents(t, rule, WithICELite(true))
			require.NoError(t, client.SetRemoteICELite(true))
			receiver, sender := connectGathered(t, server, client)
			pair := server.getSelectedPair()
			require.NotNil(t, pair)
			require.Equal(t, rule.Local, pair.Local.Address())
			require.NoError(t, receiver.SetReadDeadline(time.Now().Add(time.Second)))
			require.NoError(t, test.Stress(sender, receiver, test.Options{MsgSize: 4, MsgCount: 1}))
		})
	}
}
