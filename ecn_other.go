// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !linux && !darwin && !freebsd

package ice

import (
	"errors"
	"net"
	"net/netip"
)

func newECNPacketReader(net.PacketConn) (packetReader, error) {
	return nil, nil //nolint:nilnil // ECN is unavailable; use the normal read path.
}

func writeTrafficClass(*net.UDPConn, []byte, netip.AddrPort, uint8) (int, error) {
	return 0, errors.ErrUnsupported
}
