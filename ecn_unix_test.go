// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd

package ice

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pion/transport/v5/packetio"
	"github.com/pion/transport/v5/test"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

func TestECN(t *testing.T) {
	defer test.TimeOut(10 * time.Second).Stop()
	_, ok := parseTrafficClass([]byte{1})
	require.False(t, ok, "short control messages must be ignored")
	reader, err := newECNPacketReader(&embeddingUDPConnWrapper{})
	require.NoError(t, err)
	require.Nil(t, reader, "embedded UDP methods must not bypass wrappers")

	sender, receiver := pipe(t, []AgentOption{WithIncludeLoopback(), WithIPFilter(func(params IPFilterInfo) bool { return params.IP.IsLoopback() }), WithMulticastDNSMode(MulticastDNSModeDisabled)}, WithNetworkTypes([]NetworkType{NetworkTypeUDP4}))
	defer closePipe(t, sender, receiver)
	require.NoError(t, receiver.SetReadDeadline(time.Now().Add(5*time.Second)))
	local, ok := sender.agent.getSelectedPair().Local.(*CandidateHost)
	require.True(t, ok)
	udp := ipv4.NewPacketConn(local.conn)
	buf := make([]byte, 1)
	var attrs packetio.Attributes
	for codepoint := range uint8(4) {
		require.NoError(t, udp.SetTOS(0xb8|int(codepoint)))
		_, err = sender.Write([]byte{codepoint})
		require.NoError(t, err)
		_, attrs, err = receiver.ReadWithAttributes(buf, attrs)
		require.NoError(t, err)
		ecn, present := ECNFromAttributes(attrs)
		require.True(t, present)
		require.Equal(t, ECN(codepoint), ecn)
		require.Equal(t, codepoint, buf[0])

		dscp, present := DSCPFromAttributes(attrs)
		require.True(t, present)
		require.Equal(t, DSCP(46), dscp)

		class, present := parseTrafficClass((&ipv6.ControlMessage{TrafficClass: 0xb8 | int(codepoint)}).Marshal())
		require.True(t, present)
		require.Equal(t, 0xb8|codepoint, class)
	}
	_, err = receiver.agent.buf.Write(buf, nil)
	require.NoError(t, err)
	_, attrs, err = receiver.ReadWithAttributes(buf, attrs)
	require.NoError(t, err)
	require.Empty(t, attrs, "metadata must not leak between packets")
	require.Equal(t, uint64(5), receiver.BytesReceived())
}

func TestWriteWithTrafficClass(t *testing.T) {
	defer test.TimeOut(15 * time.Second).Stop()
	sender, receiver := pipe(t, []AgentOption{
		WithIncludeLoopback(),
		WithIPFilter(func(params IPFilterInfo) bool { return params.IP.IsLoopback() }),
		WithMulticastDNSMode(MulticastDNSModeDisabled),
	}, WithNetworkTypes([]NetworkType{NetworkTypeUDP4}))
	defer closePipe(t, sender, receiver)
	require.NoError(t, receiver.SetReadDeadline(time.Now().Add(5*time.Second)))

	payload := []byte{42}
	_, err := sender.WriteWithTrafficClass(payload, 64, 0)
	require.ErrorIs(t, err, ErrInvalidTrafficClass)
	_, err = sender.WriteWithTrafficClass(payload, 0, 4)
	require.ErrorIs(t, err, ErrInvalidTrafficClass)
	require.Zero(t, sender.PacketsSent())

	for _, tc := range []struct {
		dscp DSCP
		ecn  ECN
	}{{46, 2}, {34, 1}, {63, 3}, {0, 0}} {
		n, err := sender.WriteWithTrafficClass(payload, tc.dscp, tc.ecn)
		require.NoError(t, err)
		require.Equal(t, len(payload), n)
		_, attrs, err := receiver.ReadWithAttributes(make([]byte, 1), nil)
		require.NoError(t, err)
		dscp, ok := DSCPFromAttributes(attrs)
		require.True(t, ok)
		require.Equal(t, tc.dscp, dscp)
		ecn, ok := ECNFromAttributes(attrs)
		require.True(t, ok)
		require.Equal(t, tc.ecn, ecn)
	}
	require.Equal(t, uint64(4), sender.PacketsSent())
	require.Equal(t, uint64(4), sender.BytesSent())
}

func TestUDPMuxTrafficClass(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			addr := &net.UDPAddr{IP: net.ParseIP(host)}
			receiver, err := net.ListenUDP("udp", addr)
			if err != nil && host == "::1" {
				t.Skipf("IPv6 unavailable: %v", err)
			}
			require.NoError(t, err)
			defer func() { require.NoError(t, receiver.Close()) }()
			require.NoError(t, receiver.SetReadDeadline(time.Now().Add(5*time.Second)))
			read, err := newECNPacketReader(receiver)
			require.NoError(t, err)
			udpConn, err := net.ListenUDP("udp", addr)
			require.NoError(t, err)
			mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: udpConn})
			require.NoError(t, err)
			defer func() { require.NoError(t, mux.Close()) }()
			conn, err := mux.GetConn("a", udpConn.LocalAddr())
			require.NoError(t, err)
			other, err := mux.GetConn("b", udpConn.LocalAddr())
			require.NoError(t, err)
			defer func() { require.NoError(t, other.Close()) }()

			dest, ok := receiver.LocalAddr().(*net.UDPAddr)
			require.True(t, ok)
			remote := &CandidateHost{candidateBase{resolvedAddrPort: dest.AddrPort()}}
			local := &CandidateHost{candidateBase{conn: conn}}
			payload := []byte{42}
			_, err = local.writeToWithTrafficClass(payload, remote, 34<<2|2)
			require.NoError(t, err)
			_, err = other.WriteTo(payload, dest)
			require.NoError(t, err)
			for _, expected := range []DSCP{34, 0} {
				_, _, attrs, readErr := read(make([]byte, 1), nil)
				require.NoError(t, readErr)
				dscp, ok := DSCPFromAttributes(attrs)
				require.True(t, ok)
				require.Equal(t, expected, dscp)
			}
			require.NoError(t, conn.Close())
			_, err = local.writeToWithTrafficClass(payload, remote, 0)
			require.ErrorIs(t, err, io.ErrClosedPipe)
			local.conn = &embeddingUDPConnWrapper{}
			_, err = local.writeToWithTrafficClass(payload, remote, 0)
			require.ErrorIs(t, err, errors.ErrUnsupported)
		})
	}
}
