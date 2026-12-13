// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !linux || android

package ice

import (
	"errors"
	"net"
	"net/netip"
)

const supportsTrafficClassWrite = false

func writeTrafficClass(*net.UDPConn, []byte, netip.AddrPort, uint8) (int, error) {
	return 0, errors.ErrUnsupported
}
