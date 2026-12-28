// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux && !android

package ice

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
