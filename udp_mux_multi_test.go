// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package ice

import (
	"errors"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"github.com/pion/transport/v5/test"
	"github.com/stretchr/testify/require"
)

func TestMultiUDPMux(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()
	stdNet, err := stdnet.NewNet()
	require.NoError(t, err)

	conn1, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	conn2, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	conn3, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		// IPv6 is not supported on this machine
		t.Log("ipv6 is not supported on this machine")
	}

	muxes := []UDPMux{}
	muxV41, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: conn1})
	require.NoError(t, err)
	muxes = append(muxes, muxV41)
	muxV42, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: conn2})
	require.NoError(t, err)
	muxes = append(muxes, muxV42)
	if conn3 != nil {
		var muxV6 *UDPMuxDefault
		muxV6, err = NewUDPMuxDefault(UDPMuxParams{UDPConn: conn3})
		require.NoError(t, err)
		muxes = append(muxes, muxV6)
	}

	udpMuxMulti, err := NewMultiUDPMuxDefault(muxes...)
	require.NoError(t, err)
	defer func() {
		_ = udpMuxMulti.Close()
		_ = conn1.Close()
		_ = conn2.Close()
	}()

	wg := sync.WaitGroup{}

	wg.Add(1)
	go func() {
		defer wg.Done()
		testMultiUDPMuxConnections(t, udpMuxMulti, stdNet, nil, "ufrag1", udp)
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		testMultiUDPMuxConnections(t, udpMuxMulti, stdNet, nil, "ufrag2", udp4)
	}()

	testMultiUDPMuxConnections(t, udpMuxMulti, stdNet, nil, "ufrag3", udp6)

	wg.Wait()

	require.NoError(t, udpMuxMulti.Close())

	// Can't create more connections
	_, err = udpMuxMulti.GetConn("failufrag", conn1.LocalAddr())
	require.Error(t, err)
}

func TestMultiUDPMux_NoMuxes(t *testing.T) {
	multi, err := NewMultiUDPMuxDefault()

	require.Nil(t, multi)
	require.ErrorIs(t, err, errNoUDPMux)
}

func TestMultiUDPMux_GetConnByUfrag_NoMuxes(t *testing.T) {
	muxNilInstances := []UDPMux{nil}

	multi, err := NewMultiUDPMuxDefault(muxNilInstances...)

	require.Nil(t, multi)
	require.ErrorIs(t, err, errNilUDPMux)
}

func testMultiUDPMuxConnections(
	t *testing.T,
	udpMuxMulti *MultiUDPMuxDefault,
	networkNet transport.Net,
	localIP net.IP,
	ufrag string,
	network string,
) {
	t.Helper()

	addrs := udpMuxMulti.GetListenAddresses()
	pktConns := make([]net.PacketConn, 0, len(addrs))
	for _, addr := range addrs {
		udpAddr, ok := addr.(*net.UDPAddr)
		require.True(t, ok)
		if network == udp4 && udpAddr.IP.To4() == nil {
			continue
		} else if network == udp6 && udpAddr.IP.To4() != nil {
			continue
		}
		c, err := udpMuxMulti.GetConn(ufrag, addr)
		require.NoError(t, err, "error retrieving muxed connection for ufrag")
		pktConns = append(pktConns, c)
	}
	defer func() {
		for _, c := range pktConns {
			_ = c.Close()
		}
	}()

	// Try talking with each PacketConn
	for _, pktConn := range pktConns {
		remoteAddr, ok := pktConn.LocalAddr().(*net.UDPAddr)
		require.True(t, ok)
		remoteConn, err := networkNet.DialUDP(network, &net.UDPAddr{IP: localIP}, remoteAddr)
		require.NoError(t, err, "error dialing test UDP connection")
		testMuxConnectionPair(t, pktConn, remoteConn, ufrag)
		require.NoError(t, remoteConn.Close())
	}
}

func TestUnspecifiedUDPMux(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()
	muxNet, remoteNet, stop := newUDPMuxTestVNet(t, udpMuxTestIP1, udpMuxTestIP2)
	defer stop()

	udpMuxMulti, err := NewMultiUDPMuxFromPort(7778, UDPMuxFromPortWithNet(muxNet), UDPMuxFromPortWithNetworks(NetworkTypeUDP4))
	require.NoError(t, err)
	require.Len(t, udpMuxMulti.muxes, 2)

	testMultiUDPMuxConnections(t, udpMuxMulti, remoteNet, net.ParseIP(udpMuxTestPeerIP), "ufrag", udp4)
	require.NoError(t, udpMuxMulti.Close())
}

func TestMultiUDPMux_GetConn_NoUDPMuxAvailable(t *testing.T) {
	conn1, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		_ = conn1.Close()
	}()

	conn2, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		_ = conn2.Close()
	}()

	mux1, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: conn1})
	require.NoError(t, err)
	mux2, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: conn2})
	require.NoError(t, err)
	multi, err := NewMultiUDPMuxDefault(mux1, mux2)
	require.NoError(t, err)
	defer func() {
		_ = multi.Close()
	}()

	// Pick a port that is guaranteed not to match any listening address
	addrs := multi.GetListenAddresses()
	require.NotEmpty(t, addrs)

	udpAddr, ok := addrs[0].(*net.UDPAddr)
	require.True(t, ok, "expected *net.UDPAddr")

	// Build a set of in-use ports
	inUse := make(map[int]struct{}, len(addrs))
	for _, a := range addrs {
		if ua, ok := a.(*net.UDPAddr); ok {
			inUse[ua.Port] = struct{}{}
		}
	}

	// Find a nearby port not in use
	newPort := udpAddr.Port + 1
	for range 100 {
		if _, exists := inUse[newPort]; !exists {
			break
		}
		newPort++
	}
	missing := &net.UDPAddr{IP: udpAddr.IP, Port: newPort, Zone: udpAddr.Zone}

	pc, getErr := multi.GetConn("missing-ufrag", missing)
	require.Nil(t, pc)
	require.ErrorIs(t, getErr, errNoUDPMuxAvailable)
}

type closeErrUDPMux struct {
	UDPMux
	ret error
}

func (w *closeErrUDPMux) Close() error {
	_ = w.UDPMux.Close() // ensure underlying resources are released

	return w.ret
}

var (
	errCloseBoom   = errors.New("close boom")
	errCloseFirst  = errors.New("first close failed")
	errCloseSecond = errors.New("second close failed")
)

func TestMultiUDPMux_Close_PropagatesError(t *testing.T) {
	udp1, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	udp2, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	mux1, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udp1})
	require.NoError(t, err)
	mux2real, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udp2})
	require.NoError(t, err)

	mux2 := &closeErrUDPMux{UDPMux: mux2real, ret: errCloseBoom}

	multi, err := NewMultiUDPMuxDefault(mux1, mux2)
	require.NoError(t, err)
	got := multi.Close()

	require.ErrorIs(t, got, errCloseBoom)
}

func TestMultiUDPMux_Close_LastErrorWins(t *testing.T) {
	udpA, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	udpB, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)

	muxAReal, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udpA})
	require.NoError(t, err)
	muxBReal, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udpB})
	require.NoError(t, err)

	muxA := &closeErrUDPMux{UDPMux: muxAReal, ret: errCloseFirst}
	muxB := &closeErrUDPMux{UDPMux: muxBReal, ret: errCloseSecond}

	multi, err := NewMultiUDPMuxDefault(muxA, muxB)
	require.NoError(t, err)
	got := multi.Close()

	require.ErrorIs(t, got, errCloseSecond)
}

func TestUDPMuxFromPortOptions_Apply(t *testing.T) {
	t.Run("IPFilter", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		keepLoopbackV4 := func(ip net.IP) bool { return ip.IsLoopback() && ip.To4() != nil }
		opt := UDPMuxFromPortWithIPFilter(keepLoopbackV4)
		opt(&p)

		require.NotNil(t, p.ipFilter)
		require.True(t, p.ipFilter(net.ParseIP("127.0.0.1")))
		require.False(t, p.ipFilter(net.ParseIP("8.8.8.8")))
	})

	t.Run("Networks single", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		opt := UDPMuxFromPortWithNetworks(NetworkTypeUDP4)
		opt(&p)

		require.Len(t, p.networks, 1)
		require.Equal(t, NetworkTypeUDP4, p.networks[0])
	})

	t.Run("Networks multiple", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		opt := UDPMuxFromPortWithNetworks(NetworkTypeUDP4, NetworkTypeUDP6)
		opt(&p)

		require.Len(t, p.networks, 2)
		require.ElementsMatch(t, []NetworkType{NetworkTypeUDP4, NetworkTypeUDP6}, p.networks)
	})

	t.Run("ReadBufferSize", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		opt := UDPMuxFromPortWithReadBufferSize(4096)
		opt(&p)

		require.Equal(t, 4096, p.readBufferSize)
	})

	t.Run("WriteBufferSize", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		opt := UDPMuxFromPortWithWriteBufferSize(8192)
		opt(&p)

		require.Equal(t, 8192, p.writeBufferSize)
	})

	t.Run("TrafficClass", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		opt := UDPMuxFromPortWithTrafficClass(0xb8)
		opt(&p)

		require.NotNil(t, p.trafficClass)
		require.Equal(t, 0xb8, *p.trafficClass)
	})

	t.Run("Logger", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		logger := logging.NewDefaultLoggerFactory().NewLogger("ice-test")
		opt := UDPMuxFromPortWithLogger(logger)
		opt(&p)

		require.NotNil(t, p.logger)
		require.Equal(t, logger, p.logger)
	})

	t.Run("Net", func(t *testing.T) {
		var p multiUDPMuxFromPortParam

		n, err := stdnet.NewNet()
		require.NoError(t, err)

		opt := UDPMuxFromPortWithNet(n)
		opt(&p)

		require.NotNil(t, p.net)
		require.Equal(t, n, p.net)
	})
}

func TestNewMultiUDPMuxFromPort_PortInUse_ListenErrorAndCleanup(t *testing.T) {
	pre, err := net.ListenUDP(udp, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() {
		_ = pre.Close()
	}()

	srvAddr, ok := pre.LocalAddr().(*net.UDPAddr)
	require.True(t, ok, "pre.LocalAddr is not *net.UDPAddr")
	port := srvAddr.Port

	multi, buildErr := NewMultiUDPMuxFromPort(port, UDPMuxFromPortWithLoopback(), UDPMuxFromPortWithNetworks(NetworkTypeUDP4))

	require.Nil(t, multi)
	require.Error(t, buildErr)
}

func TestNewMultiUDPMuxFromPort_Success_SetsBuffers(t *testing.T) {
	multi, err := NewMultiUDPMuxFromPort(0, UDPMuxFromPortWithLoopback(), UDPMuxFromPortWithNetworks(NetworkTypeUDP4), UDPMuxFromPortWithReadBufferSize(4096), UDPMuxFromPortWithWriteBufferSize(8192))
	require.NoError(t, err)
	require.NotNil(t, multi)

	addrs := multi.GetListenAddresses()
	require.NotEmpty(t, addrs)

	require.NoError(t, multi.Close())
}

func TestNewMultiUDPMuxFromPort_InvalidTrafficClass(t *testing.T) {
	multi, err := NewMultiUDPMuxFromPort(
		0,
		UDPMuxFromPortWithLoopback(),
		UDPMuxFromPortWithNetworks(NetworkTypeUDP4),
		UDPMuxFromPortWithTrafficClass(256),
	)

	require.Nil(t, multi)
	require.ErrorIs(t, err, errInvalidTrafficClass)
}

func TestNewMultiUDPMuxFromPort_CleanupClosesAll(t *testing.T) {
	stdNet, err := stdnet.NewNet()
	require.NoError(t, err)

	_, addrs, err := localInterfaces(stdNet, nil, nil, []NetworkType{NetworkTypeUDP4, NetworkTypeUDP6}, true)
	require.NoError(t, err)
	if len(addrs) < 2 {
		t.Skip("need at least two local addresses to hit partial-success then failure")
	}

	second := addrs[1].addr
	l2, err := stdNet.ListenUDP("udp", &net.UDPAddr{IP: second.AsSlice(), Port: 0, Zone: second.Zone()})
	require.NoError(t, err)
	defer func() {
		_ = l2.Close()
	}()

	udpAddr2, ok := l2.LocalAddr().(*net.UDPAddr)
	require.True(t, ok, "LocalAddr is not *net.UDPAddr")
	picked := udpAddr2.Port

	preBinds := []net.PacketConn{l2}
	for i := 2; i < len(addrs); i++ {
		a := addrs[i].addr
		l, e := stdNet.ListenUDP("udp", &net.UDPAddr{IP: a.AsSlice(), Port: picked, Zone: a.Zone()})
		if e == nil {
			preBinds = append(preBinds, l)
		}
	}
	t.Cleanup(func() {
		for _, c := range preBinds {
			_ = c.Close()
		}
	})

	require.GreaterOrEqual(t, len(preBinds), 1, "need at least one prebound address after the first")

	multi, buildErr := NewMultiUDPMuxFromPort(picked, UDPMuxFromPortWithNet(stdNet), UDPMuxFromPortWithNetworks(NetworkTypeUDP4, NetworkTypeUDP6), UDPMuxFromPortWithLoopback())
	require.Nil(t, multi)
	require.Error(t, buildErr)

	first := addrs[0].addr
	rebind, err := stdNet.ListenUDP("udp", &net.UDPAddr{IP: first.AsSlice(), Port: picked, Zone: first.Zone()})
	require.NoError(t, err, "expected first address/port to be free after cleanup")
	_ = rebind.Close()
}

type unavailableAddrNet struct {
	transport.Net
	availableIP string
}

func (n unavailableAddrNet) ListenUDP(network string, addr *net.UDPAddr) (transport.UDPConn, error) {
	if addr.IP.String() != n.availableIP {
		return nil, &net.OpError{Op: "listen", Net: network, Addr: addr, Err: syscall.EADDRNOTAVAIL}
	}

	return n.Net.ListenUDP(network, addr)
}

func TestNewMultiUDPMuxFromPort_UnavailableAddress(t *testing.T) {
	muxNet, peerNet, stop := newUDPMuxTestVNet(t, udpMuxTestIP1, udpMuxTestIP2)
	defer stop()

	for _, available := range []string{udpMuxTestIP1, udpMuxTestIP2, ""} {
		mux, err := NewMultiUDPMuxFromPort(7778,
			UDPMuxFromPortWithNet(unavailableAddrNet{Net: muxNet, availableIP: available}),
			UDPMuxFromPortWithNetworks(NetworkTypeUDP4))
		require.ErrorIs(t, err, syscall.EADDRNOTAVAIL)
		if available == "" {
			require.Nil(t, mux)

			continue
		}

		require.NotNil(t, mux)
		require.Len(t, mux.GetListenAddresses(), 1)
		require.Equal(t, net.JoinHostPort(available, "7778"), mux.GetListenAddresses()[0].String())
		testMultiUDPMuxConnections(t, mux, peerNet, net.ParseIP(udpMuxTestPeerIP), "ufrag", udp4)
		require.NoError(t, mux.Close())
	}
}
