// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux || darwin || freebsd

package ice

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"runtime"

	"github.com/pion/transport/v5/packetio"
	"golang.org/x/sys/unix"
)

func newECNPacketReader(conn net.PacketConn) (packetReader, error) {
	// Match only raw sockets so promoted UDP methods cannot bypass wrappers.
	udp, ok := conn.(*net.UDPConn)
	if !ok {
		return nil, nil //nolint:nilnil
	}
	raw, err := udp.SyscallConn()
	if err != nil {
		return nil, err
	}

	// Try both families so dual-stack sockets can report ECN for either.
	var ipv4Err, ipv6Err error
	if err = raw.Control(func(fd uintptr) {
		ipv4Err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_RECVTOS, 1)        //nolint:gosec // Unix file descriptors fit in int.
		ipv6Err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_RECVTCLASS, 1) //nolint:gosec // Unix file descriptors fit in int.
	}); err != nil {
		return nil, err
	}
	if ipv4Err != nil && ipv6Err != nil {
		return nil, errors.Join(ipv4Err, ipv6Err)
	}

	var oob [128]byte

	return func(buf []byte, attrs packetio.Attributes) (int, netip.AddrPort, packetio.Attributes, error) {
		n, oobn, flags, addr, readErr := udp.ReadMsgUDPAddrPort(buf, oob[:])
		if readErr == nil && flags&unix.MSG_CTRUNC == 0 {
			if class, present := parseTrafficClass(oob[:oobn]); present {
				attrs.Set(trafficClassAttributeKey, class)
			}
		}

		return n, addr, attrs, readErr
	}, nil
}

func parseTrafficClass(oob []byte) (uint8, bool) {
	ipv4Type := int32(unix.IP_TOS)
	if runtime.GOOS != "linux" {
		ipv4Type = unix.IP_RECVTOS
	}
	// ParseOneSocketControlMessage requires a complete header.
	for len(oob) >= unix.CmsgLen(0) {
		header, data, rest, err := unix.ParseOneSocketControlMessage(oob)
		if err != nil {
			break
		}
		oob = rest
		switch {
		case header.Level == unix.IPPROTO_IP && header.Type == ipv4Type && len(data) == 1:
			return data[0], true
		case header.Level == unix.IPPROTO_IPV6 && header.Type == unix.IPV6_TCLASS && len(data) == 4:
			return uint8(binary.NativeEndian.Uint32(data) & 0xff), true
		}
	}

	return 0, false
}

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
