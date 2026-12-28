// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux && !android

package ice

import (
	"encoding/binary"
	"net"
	"net/netip"

	"golang.org/x/sys/unix"
)

const supportsTrafficClassWrite = true

// Use a control message so concurrent writes on a shared socket cannot inherit this class.
func writeTrafficClass(conn *net.UDPConn, buf []byte, dst netip.AddrPort, class uint8) (int, error) {
	header := unix.Cmsghdr{Level: unix.IPPROTO_IP, Type: unix.IP_TOS}
	if dst.Addr().Unmap().Is6() {
		header.Level, header.Type = unix.IPPROTO_IPV6, unix.IPV6_TCLASS
	}
	header.SetLen(unix.CmsgLen(4))
	var control [unix.SizeofCmsghdr + 8]byte
	if _, err := binary.Encode(control[:], binary.NativeEndian, header); err != nil {
		return 0, err
	}
	binary.NativeEndian.PutUint32(control[unix.CmsgLen(0):], uint32(class))
	n, _, err := conn.WriteMsgUDPAddrPort(buf, control[:unix.CmsgSpace(4)], dst)

	return n, err
}
