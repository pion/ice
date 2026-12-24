// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package ice

import (
	"errors"
	"fmt"
	"net"

	"github.com/pion/ice/v5/internal/netutil"
	"github.com/pion/logging"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

// MultiUDPMuxDefault implements both UDPMux and AllConnsGetter,
// allowing users to pass multiple UDPMux instances to the ICE agent
// configuration.
type MultiUDPMuxDefault struct {
	muxes          []UDPMux
	localAddrToMux map[string]UDPMux
}

// NewMultiUDPMuxDefault creates an instance of MultiUDPMuxDefault that
// uses the provided UDPMux instances.
func NewMultiUDPMuxDefault(muxes ...UDPMux) (*MultiUDPMuxDefault, error) {
	if len(muxes) == 0 {
		return nil, errNoUDPMux
	}

	addrToMux := make(map[string]UDPMux)
	for i, mux := range muxes {
		if mux == nil {
			return nil, fmt.Errorf("%w: index %d", errNilUDPMux, i)
		}

		for _, addr := range mux.GetListenAddresses() {
			addrToMux[addr.String()] = mux
		}
	}

	owned := make([]UDPMux, len(muxes))
	copy(owned, muxes)

	return &MultiUDPMuxDefault{
		muxes:          owned,
		localAddrToMux: addrToMux,
	}, nil
}

// GetConn returns a PacketConn given the connection's ufrag and network
// creates the connection if an existing one can't be found.
func (m *MultiUDPMuxDefault) GetConn(ufrag string, addr net.Addr) (net.PacketConn, error) {
	mux, ok := m.localAddrToMux[addr.String()]
	if !ok {
		return nil, errNoUDPMuxAvailable
	}

	return mux.GetConn(ufrag, addr)
}

// RemoveConnByUfrag stops and removes the muxed packet connection
// from all underlying UDPMux instances.
func (m *MultiUDPMuxDefault) RemoveConnByUfrag(ufrag string) {
	for _, mux := range m.muxes {
		mux.RemoveConnByUfrag(ufrag)
	}
}

// Close the multi mux, no further connections could be created.
func (m *MultiUDPMuxDefault) Close() error {
	var err error
	for _, mux := range m.muxes {
		if e := mux.Close(); e != nil {
			err = e
		}
	}

	return err
}

// GetListenAddresses returns the list of addresses that this mux is listening on.
func (m *MultiUDPMuxDefault) GetListenAddresses() []net.Addr {
	addrs := make([]net.Addr, 0, len(m.localAddrToMux))
	for _, mux := range m.muxes {
		addrs = append(addrs, mux.GetListenAddresses()...)
	}

	return addrs
}

// NewMultiUDPMuxFromPort listens on the selected interface addresses on the provided port.
// If some addresses are unavailable at bind time, it returns their errors alongside
// a mux for the addresses it bound. The caller must close any non-nil mux, even
// when an error is returned. Other bind failures close all sockets and return a nil mux.
func NewMultiUDPMuxFromPort(port int, opts ...UDPMuxFromPortOption) (*MultiUDPMuxDefault, error) { //nolint:cyclop
	params := multiUDPMuxFromPortParam{
		networks: []NetworkType{NetworkTypeUDP4, NetworkTypeUDP6},
	}
	for _, opt := range opts {
		opt(&params)
	}

	if params.net == nil {
		var err error
		if params.net, err = stdnet.NewNet(); err != nil {
			return nil, fmt.Errorf("failed to create network: %w", err)
		}
	}

	_, addrs, err := localInterfaces(params.net, params.ifFilter, params.ipFilter, params.networks, params.includeLoopback)
	if err != nil {
		return nil, err
	}

	var bindErrors []error
	conns := make([]net.PacketConn, 0, len(addrs))
	for _, addr := range addrs {
		conn, listenErr := params.net.ListenUDP("udp", &net.UDPAddr{
			IP:   addr.addr.AsSlice(),
			Port: port,
			Zone: addr.addr.Zone(),
		})
		if listenErr != nil {
			bindErrors = append(bindErrors, listenErr)
			if netutil.IsAddrUnavailable(listenErr) {
				continue
			}
			err = listenErr

			break
		}
		if params.readBufferSize > 0 {
			_ = conn.SetReadBuffer(params.readBufferSize)
		}
		if params.writeBufferSize > 0 {
			_ = conn.SetWriteBuffer(params.writeBufferSize)
		}
		if params.trafficClass != nil {
			if *params.trafficClass < 0 || *params.trafficClass > 255 {
				err = errInvalidTrafficClass

				break
			}
			if setErr := setPacketConnTrafficClass(conn, *params.trafficClass); setErr != nil {
				err = setErr

				break
			}
		}
		conns = append(conns, conn)
	}

	if err != nil || (len(conns) == 0 && len(bindErrors) > 0) {
		for _, conn := range conns {
			_ = conn.Close()
		}

		return nil, errors.Join(bindErrors...)
	}

	muxes := make([]UDPMux, 0, len(conns))
	for _, conn := range conns {
		mux, muxErr := NewUDPMuxDefault(UDPMuxParams{
			Logger:  params.logger,
			UDPConn: conn,
			Net:     params.net,
		})
		if muxErr != nil {
			return nil, muxErr
		}

		muxes = append(muxes, mux)
	}

	multi, err := NewMultiUDPMuxDefault(muxes...)
	if err != nil {
		return nil, err
	}

	return multi, errors.Join(bindErrors...)
}

// UDPMuxFromPortOption provide options for NewMultiUDPMuxFromPort.
type UDPMuxFromPortOption func(*multiUDPMuxFromPortParam)

var errInvalidTrafficClass = errors.New("traffic class must be in range 0..255")

type multiUDPMuxFromPortParam struct {
	ifFilter        func(string) (keep bool)
	ipFilter        func(ip net.IP) (keep bool)
	networks        []NetworkType
	readBufferSize  int
	writeBufferSize int
	trafficClass    *int
	logger          logging.LeveledLogger
	includeLoopback bool
	net             transport.Net
}

// UDPMuxFromPortWithInterfaceFilter set the filter to filter out interfaces that should not be used.
func UDPMuxFromPortWithInterfaceFilter(f func(string) (keep bool)) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.ifFilter = f
	}
}

// UDPMuxFromPortWithIPFilter set the filter to filter out IP addresses that should not be used.
func UDPMuxFromPortWithIPFilter(f func(ip net.IP) (keep bool)) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.ipFilter = f
	}
}

// UDPMuxFromPortWithNetworks set the networks that should be used. default is both IPv4 and IPv6.
func UDPMuxFromPortWithNetworks(networks ...NetworkType) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.networks = networks
	}
}

// UDPMuxFromPortWithReadBufferSize set the UDP connection read buffer size.
func UDPMuxFromPortWithReadBufferSize(size int) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.readBufferSize = size
	}
}

// UDPMuxFromPortWithWriteBufferSize set the UDP connection write buffer size.
func UDPMuxFromPortWithWriteBufferSize(size int) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.writeBufferSize = size
	}
}

// UDPMuxFromPortWithTrafficClass sets the IPv4 TOS / IPv6 traffic class
// value for UDP packets sent by muxes created with NewMultiUDPMuxFromPort.
func UDPMuxFromPortWithTrafficClass(trafficClass int) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.trafficClass = &trafficClass
	}
}

// UDPMuxFromPortWithLogger set the logger for the created UDPMux.
func UDPMuxFromPortWithLogger(logger logging.LeveledLogger) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.logger = logger
	}
}

// UDPMuxFromPortWithLoopback set loopback interface should be included.
func UDPMuxFromPortWithLoopback() UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.includeLoopback = true
	}
}

// UDPMuxFromPortWithNet sets the network transport to use.
func UDPMuxFromPortWithNet(n transport.Net) UDPMuxFromPortOption {
	return func(p *multiUDPMuxFromPortParam) {
		p.net = n
	}
}
