// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package ice

import (
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v5/internal/fakenet"
	"github.com/pion/logging"
	"github.com/pion/stun/v5"
	"github.com/pion/transport/v5/test"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/turn/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingSelector struct {
	handledBindingRequest bool
	handledSuccess        bool
}

func (r *recordingSelector) Start() {}

func (r *recordingSelector) ContactCandidates() {}

func (r *recordingSelector) PendingNomination() *atomic.Pointer[pendingNomination] { return nil }

func (r *recordingSelector) PingCandidate(Candidate, Candidate) {}

func (r *recordingSelector) HandleSuccessResponse(*stun.Message, Candidate, Candidate, netip.AddrPort) {
	r.handledSuccess = true
}

func (r *recordingSelector) HandleBindingRequest(*stun.Message, Candidate, Candidate) {
	r.handledBindingRequest = true
}

type blockingWritePacketConn struct {
	writeStarted     chan struct{}
	writeStartedOnce sync.Once
	closed           chan struct{}
	closeOnce        sync.Once
}

type localCandidatePacketConn struct {
	addr       net.Addr
	closeCount atomic.Int32
}

func (c *localCandidatePacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	return 0, c.addr, io.EOF
}

func (c *localCandidatePacketConn) WriteTo(payload []byte, _ net.Addr) (int, error) {
	return len(payload), nil
}

func (c *localCandidatePacketConn) Close() error {
	c.closeCount.Add(1)

	return nil
}

func (c *localCandidatePacketConn) LocalAddr() net.Addr              { return c.addr }
func (c *localCandidatePacketConn) SetDeadline(time.Time) error      { return nil }
func (c *localCandidatePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *localCandidatePacketConn) SetWriteDeadline(time.Time) error { return nil }

func newBlockingWritePacketConn() *blockingWritePacketConn {
	return &blockingWritePacketConn{
		writeStarted: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (b *blockingWritePacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-b.closed

	return 0, nil, io.EOF
}

func (b *blockingWritePacketConn) WriteTo([]byte, net.Addr) (int, error) {
	b.writeStartedOnce.Do(func() {
		close(b.writeStarted)
	})

	<-b.closed

	return 0, io.ErrClosedPipe
}

func (b *blockingWritePacketConn) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
	})

	return nil
}

func (b *blockingWritePacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1}
}

func (b *blockingWritePacketConn) SetDeadline(time.Time) error {
	return nil
}

func (b *blockingWritePacketConn) SetReadDeadline(time.Time) error {
	return nil
}

func (b *blockingWritePacketConn) SetWriteDeadline(time.Time) error {
	return nil
}

type blockingMuxedPacketConn struct {
	muxReaders
	*blockingWritePacketConn
	refs       atomic.Int32
	closeCount atomic.Int32
}

func (b *blockingMuxedPacketConn) SetWriteDeadline(time.Time) error {
	return b.blockingWritePacketConn.Close()
}

func newBlockingMuxedPacketConn() *blockingMuxedPacketConn {
	return &blockingMuxedPacketConn{blockingWritePacketConn: newBlockingWritePacketConn()}
}

func (b *blockingMuxedPacketConn) readFromContext(ctx context.Context, _ []byte) (int, net.Addr, error) {
	select {
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	case <-b.closed:
		return 0, nil, io.EOF
	}
}

func (b *blockingMuxedPacketConn) Close() error {
	b.closeCount.Add(1)

	return b.blockingWritePacketConn.Close()
}

func TestAgentCloseAbortsBlockedCandidateWrite(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(2 * time.Second).Stop()

	agent, err := NewAgent()
	require.NoError(t, err)

	conn := newBlockingWritePacketConn()
	local, err := NewCandidateHost(&CandidateHostConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.1", Port: 1, Component: ComponentRTP})
	require.NoError(t, err)
	local.start(agent, conn, agent.startedCh)

	remote, err := NewCandidateHost(&CandidateHostConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.2", Port: 2, Component: ComponentRTP})
	require.NoError(t, err)

	msg, err := stun.Build(stun.BindingRequest, stun.TransactionID)
	require.NoError(t, err)

	runErr := make(chan error, 1)
	go func() {
		runErr <- agent.loop.Run(agent.loop, func(context.Context) {
			agent.sendSTUN(msg, local, remote)
		})
	}()

	select {
	case <-conn.writeStarted:
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for candidate write to block")
	}

	closeErr := make(chan error, 1)
	go func() {
		closeErr <- agent.Close()
	}()

	select {
	case <-conn.closed:
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for close to abort candidate I/O")
	}

	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for agent close")
	}

	require.NoError(t, <-runErr)
}

func TestAgentCloseAbortsBlockedSharedCandidateWrite(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(2 * time.Second).Stop()

	agent, err := NewAgent()
	require.NoError(t, err)

	muxedConn := newBlockingMuxedPacketConn()
	// A separate mux reference keeps the transport open until after agent shutdown.
	held := newSharedPacketConn(muxedConn, &muxedConn.refs)
	defer func() { _ = held.Close() }()
	localA, err := NewCandidateHost(&CandidateHostConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.1", Port: 1, Component: ComponentRTP})
	require.NoError(t, err)
	localA.start(agent, newSharedPacketConn(muxedConn, &muxedConn.refs), agent.startedCh)

	localB, err := NewCandidateHost(&CandidateHostConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.1", Port: 2, Component: ComponentRTP})
	require.NoError(t, err)
	localB.start(agent, newSharedPacketConn(muxedConn, &muxedConn.refs), agent.startedCh)

	remote, err := NewCandidateHost(&CandidateHostConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.2", Port: 3, Component: ComponentRTP})
	require.NoError(t, err)

	msg, err := stun.Build(stun.BindingRequest, stun.TransactionID)
	require.NoError(t, err)

	runErr := make(chan error, 1)
	go func() {
		runErr <- agent.loop.Run(agent.loop, func(context.Context) {
			agent.sendSTUN(msg, localA, remote)
		})
	}()

	select {
	case <-muxedConn.writeStarted:
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for shared candidate write to block")
	}

	closeErr := make(chan error, 1)
	go func() {
		closeErr <- agent.Close()
	}()

	select {
	case <-muxedConn.closed:
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for close to abort shared candidate I/O")
	}

	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(time.Second):
		require.Fail(t, "timed out waiting for agent close")
	}

	require.NoError(t, <-runErr)
	require.Equal(t, int32(1), muxedConn.refs.Load())
	require.NoError(t, held.Close())
	require.Equal(t, int32(0), muxedConn.refs.Load())
	require.Equal(t, int32(1), muxedConn.closeCount.Load())
}

func TestHandlePeerReflexive(t *testing.T) { //nolint:cyclop,maintidx
	defer test.CheckRoutines(t)()

	// Limit runtime in case of deadlocks
	defer test.TimeOut(time.Second * 2).Stop()

	t.Run("UDP prflx candidate from handleInbound()", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			sel := &controllingSelector{agent: agent, log: agent.log}
			agent.selector = sel

			hostConfig := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1}
			local, err := NewCandidateHost(&hostConfig)
			local.conn = &fakenet.MockPacketConn{}
			require.NoError(t, err)

			remote := netip.MustParseAddrPort("172.17.0.3:999")

			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(local.Priority()), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)

			// Length of remote candidate list must be one now
			require.Len(t, agent.remoteCandidates, 1)

			// Length of remote candidate list for a network type must be 1
			set := agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)

			c := set[0]

			require.Equal(t, CandidateTypePeerReflexive, c.Type())
			require.Equal(t, "172.17.0.3", c.Address())
			require.Equal(t, 999, c.Port())
		}))
	})

	t.Run("Resolved mDNS candidate is matched instead of creating prflx", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			sel := &controllingSelector{agent: agent, log: agent.log}
			agent.selector = sel

			local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1})
			require.NoError(t, err)
			local.conn = &fakenet.MockPacketConn{}

			remoteMDNS, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "1f4712db-ea17-4bcf-a596-105139dfd8bf.local", Port: 999, Component: 1})
			require.NoError(t, err)
			// Resolve and register the candidate with the same calls
			// resolveAndAddMulticastCandidate makes after its mDNS query
			// returns; only the query itself is skipped here.
			require.NoError(t, remoteMDNS.setIPAddr(netip.MustParseAddr("172.17.0.3")))
			// nolint: contextcheck
			require.True(t, agent.addRemoteCandidate(remoteMDNS))

			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(local.Priority()), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, netip.MustParseAddrPort("172.17.0.3:999"))

			// The inbound traffic must match the resolved mDNS candidate by
			// transport address rather than surfacing a duplicate prflx
			// candidate for the same remote.
			// See:
			//  - https://datatracker.ietf.org/doc/html/rfc8445#section-7.3.1.3
			//  - https://datatracker.ietf.org/doc/html/rfc8445#section-4
			//  - (expired draft) https://datatracker.ietf.org/doc/html/draft-ietf-mmusic-mdns-ice-candidates-03#section-3.2.1
			set := agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			require.Same(t, Candidate(remoteMDNS), set[0])
			require.Equal(t, "1f4712db-ea17-4bcf-a596-105139dfd8bf.local", set[0].Address())
		}))
	})

	t.Run("prflx candidate priority comes from inbound PRIORITY", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			sel := &controllingSelector{agent: agent, log: agent.log}
			agent.selector = sel

			local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1})
			require.NoError(t, err)
			local.conn = &fakenet.MockPacketConn{}

			remote := netip.MustParseAddrPort("172.17.0.3:999")
			remotePriority := uint32(123456)

			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(remotePriority), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)

			set := agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)

			c := set[0]
			require.Equal(t, CandidateTypePeerReflexive, c.Type())
			require.Equal(t, remotePriority, c.Priority())
		}))
	})

	t.Run("Signaled host candidate replaces existing remote prflx candidate", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			sel := &controllingSelector{agent: agent, log: agent.log}
			agent.selector = sel

			local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1})
			require.NoError(t, err)
			local.conn = &fakenet.MockPacketConn{}
			agent.localCandidates[local.NetworkType()] = []Candidate{local}

			remote := netip.MustParseAddrPort("172.17.0.3:999")
			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(uint32(99999)), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)

			set := agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			prflx := set[0]
			require.Equal(t, CandidateTypePeerReflexive, prflx.Type())
			require.Len(t, agent.checklist, 1)
			pair := agent.checklist[0]
			require.Equal(t, prflx, pair.Remote)

			local.addRemoteCandidateCache(prflx, remote)
			prflx.seen(false)
			prflx.seen(true)
			oldLastReceived := prflx.LastReceived()
			oldLastSent := prflx.LastSent()
			oldPriority := pair.priority()
			agent.setSelectedPair(pair)
			sel.nominatedPair = pair

			host, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "172.17.0.3", Port: 999, Component: 1})
			require.NoError(t, err)
			agent.addRemoteCandidate(host) // nolint:contextcheck

			set = agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			require.Equal(t, CandidateTypeHost, set[0].Type())
			require.Equal(t, host, set[0])

			updatedPair := agent.findPair(local, host)
			require.NotNil(t, updatedPair)
			require.NotSame(t, pair, updatedPair)
			require.Equal(t, host, updatedPair.Remote)
			require.Equal(t, oldPriority, updatedPair.priority())
			require.False(t, updatedPair.Remote.LastReceived().IsZero())
			require.WithinDuration(t, oldLastReceived, updatedPair.Remote.LastReceived(), 10*time.Millisecond)
			require.False(t, updatedPair.Remote.LastSent().IsZero())
			require.WithinDuration(t, oldLastSent, updatedPair.Remote.LastSent(), 10*time.Millisecond)
			require.Equal(t, prflx, pair.Remote)
			require.Same(t, updatedPair, agent.getSelectedPair())
			require.Same(t, updatedPair, sel.nominatedPair)
			cached, ok := local.remoteCandidateCaches.Load(canonicalAddrPort(remote))
			require.True(t, ok)
			require.Equal(t, host, cached)
		}))
	})

	t.Run("Signaled srflx candidate replaces existing remote prflx candidate", func(t *testing.T) { // nolint:dupl
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &controllingSelector{agent: agent, log: agent.log}

			local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1})
			require.NoError(t, err)
			local.conn = &fakenet.MockPacketConn{}
			agent.localCandidates[local.NetworkType()] = []Candidate{local}

			remote := netip.MustParseAddrPort("172.17.0.3:999")
			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(uint32(99999)), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)

			set := agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			prflx := set[0]
			require.Equal(t, CandidateTypePeerReflexive, prflx.Type())
			require.Len(t, agent.checklist, 1)
			pair := agent.checklist[0]
			require.Equal(t, prflx, pair.Remote)

			local.addRemoteCandidateCache(prflx, remote)
			oldPriority := pair.priority()
			pair.consentStartedAt = time.Now()
			agent.revokeConsent(pair)

			srflx, err := NewCandidateServerReflexive(&CandidateServerReflexiveConfig{Network: "udp", Address: "172.17.0.3", Port: 999, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "0.0.0.0"}, {Key: "rport", Value: "0"}}})
			require.NoError(t, err)
			agent.addRemoteCandidate(srflx) // nolint:contextcheck

			set = agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			require.Equal(t, CandidateTypeServerReflexive, set[0].Type())
			require.Equal(t, srflx, set[0])

			updatedPair := agent.findPair(local, srflx)
			require.NotNil(t, updatedPair)
			require.NotSame(t, pair, updatedPair)
			require.True(t, updatedPair.consentRevoked)
			require.Equal(t, pair.consentStartedAt, updatedPair.consentStartedAt)
			require.Equal(t, srflx, updatedPair.Remote)
			require.Equal(t, oldPriority, updatedPair.priority())
			require.Equal(t, prflx, pair.Remote)
			cached, ok := local.remoteCandidateCaches.Load(canonicalAddrPort(remote))
			require.True(t, ok)
			require.Equal(t, srflx, cached)
		}))
	})

	t.Run("Signaled relay candidate replaces existing remote prflx candidate", func(t *testing.T) { // nolint:dupl
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &controllingSelector{agent: agent, log: agent.log}

			local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1})
			require.NoError(t, err)
			local.conn = &fakenet.MockPacketConn{}
			agent.localCandidates[local.NetworkType()] = []Candidate{local}

			remote := netip.MustParseAddrPort("172.17.0.3:999")
			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(uint32(99999)), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)

			set := agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			prflx := set[0]
			require.Equal(t, CandidateTypePeerReflexive, prflx.Type())
			require.Len(t, agent.checklist, 1)
			pair := agent.checklist[0]
			require.Equal(t, prflx, pair.Remote)

			local.addRemoteCandidateCache(prflx, remote)
			oldPriority := pair.priority()

			relay, err := NewCandidateRelay(&CandidateRelayConfig{Network: "udp", Address: "172.17.0.3", Port: 999, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "0.0.0.0"}, {Key: "rport", Value: "0"}}})
			require.NoError(t, err)
			agent.addRemoteCandidate(relay) // nolint:contextcheck

			set = agent.remoteCandidates[local.NetworkType()]
			require.Len(t, set, 1)
			require.Equal(t, CandidateTypeRelay, set[0].Type())
			require.Equal(t, relay, set[0])

			updatedPair := agent.findPair(local, relay)
			require.NotNil(t, updatedPair)
			require.NotSame(t, pair, updatedPair)
			require.Equal(t, relay, updatedPair.Remote)
			require.Equal(t, oldPriority, updatedPair.priority())
			require.Equal(t, prflx, pair.Remote)
			cached, ok := local.remoteCandidateCaches.Load(canonicalAddrPort(remote))
			require.True(t, ok)
			require.Equal(t, relay, cached)
		}))
	})

	t.Run("AcceptanceMinWait: prflx not accepted until replaced", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.isControlling.Store(true)
			agent.remoteUfrag = "remoteUfrag"
			agent.remotePwd = "remotePwd"
			agent.hostAcceptanceMinWait = 0
			agent.prflxAcceptanceMinWait = time.Hour

			local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1})
			require.NoError(t, err)
			local.conn = &fakenet.MockPacketConn{}
			agent.localCandidates[local.NetworkType()] = []Candidate{local}

			prflx, err := NewCandidatePeerReflexive(&CandidatePeerReflexiveConfig{Network: "udp", Address: "1.2.3.4", Port: 999, Component: 1})
			require.NoError(t, err)
			agent.addRemoteCandidate(prflx) // nolint:contextcheck

			pair := agent.findPair(local, prflx)
			require.NotNil(t, pair)
			require.Equal(t, CandidateTypeHost, pair.Local.Type())
			require.Equal(t, CandidateTypePeerReflexive, pair.Remote.Type())
			pair.state = CandidatePairStateSucceeded

			sel := &controllingSelector{agent: agent, log: agent.log}
			sel.Start()

			// With prflxAcceptanceMinWait set high, remote prflx candidate should not be nominatable.
			sel.ContactCandidates()
			require.Nil(t, sel.nominatedPair)
			require.False(t, pair.nominated)

			// Trickle the signaled candidate for the same transport address.
			signaled, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "1.2.3.4", Port: 999, Component: 1})
			require.NoError(t, err)
			agent.addRemoteCandidate(signaled) // nolint:contextcheck

			updatedPair := agent.findPair(local, signaled)
			require.NotNil(t, updatedPair)
			require.NotSame(t, pair, updatedPair)
			require.Equal(t, CandidateTypePeerReflexive, pair.Remote.Type())
			require.Equal(t, signaled, updatedPair.Remote)
			require.Equal(t, CandidateTypeHost, updatedPair.Remote.Type())

			// The updated pair is ready for a nomination request.
			sel.ContactCandidates()
			require.NotNil(t, sel.nominatedPair)
			require.Same(t, updatedPair, sel.nominatedPair)
			require.Equal(t, CandidateTypeHost, sel.nominatedPair.Local.Type())
			require.Equal(t, CandidateTypeHost, sel.nominatedPair.Remote.Type())
			assert.False(t, updatedPair.nominated, "nomination awaits the success response")
		}))
	})

	t.Run("Bad network type with handleInbound()", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &controllingSelector{agent: agent, log: agent.log}

			hostConfig := CandidateHostConfig{Network: "tcp", Address: "192.168.0.2", Port: 777, Component: 1}
			local, err := NewCandidateHost(&hostConfig)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(nil, local, netip.AddrPort{})
			require.Len(t, agent.remoteCandidates, 0)
		}))
	})

	t.Run("prflx candidate is stored even when network type is disabled", func(t *testing.T) {
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeTCP4})}
		agent, err := NewAgent()
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &recordingSelector{}

			hostConfig := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1}
			local, err := NewCandidateHost(&hostConfig)
			local.conn = &fakenet.MockPacketConn{}
			require.NoError(t, err)

			remote := netip.MustParseAddrPort("172.17.0.3:999")

			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), UseCandidate(), AttrControlling(agent.tieBreaker), PriorityAttr(local.Priority()), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)
			require.Len(t, agent.remoteCandidates, 1)
			require.Len(t, agent.remoteCandidates[NetworkTypeUDP4], 1)
		}))
	})

	t.Run("Success from unknown remote, prflx candidate MUST only be created via Binding Request", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &controllingSelector{agent: agent, log: agent.log}
			tID := [stun.TransactionIDSize]byte{}
			copy(tID[:], "ABC")
			agent.pendingBindingRequests = []bindingRequest{{timestamp: time.Now(), transactionID: tID, destination: netip.AddrPort{}}}

			hostConfig := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1}
			local, err := NewCandidateHost(&hostConfig)
			local.conn = &fakenet.MockPacketConn{}
			require.NoError(t, err)

			remote := netip.MustParseAddrPort("172.17.0.3:999")
			msg, err := stun.Build(stun.BindingSuccess, stun.NewTransactionIDSetter(tID), stun.NewShortTermIntegrity(agent.remotePwd), stun.Fingerprint)
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)
			require.Len(t, agent.remoteCandidates, 0)
		}))
	})
}

func TestRelayNotPairedWithMulticastDNSCandidate(t *testing.T) {
	for _, remoteFirst := range []bool{false, true} {
		agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
		require.NoError(t, err)

		host, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.0.2.1", Port: 5000, Component: 1})
		require.NoError(t, err)
		relay, err := NewCandidateRelay(&CandidateRelayConfig{Network: "udp", Address: "192.0.2.2", Port: 5000, Component: 1})
		require.NoError(t, err)

		mDNSRemote, err := UnmarshalCandidate("1 1 udp 2130706431 remote.local 5000 typ host")
		require.NoError(t, err)
		require.NoError(t, mDNSRemote.setIPAddr(netip.MustParseAddr("192.0.2.3")))
		remote, err := UnmarshalCandidate("2 1 udp 2130706431 192.0.2.4 5000 typ host")
		require.NoError(t, err)

		addRemotes := func() {
			require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
				agent.addRemoteCandidate(mDNSRemote) //nolint:contextcheck
				agent.addRemoteCandidate(remote)     //nolint:contextcheck
			}))
		}
		if remoteFirst {
			addRemotes()
		}
		require.NoError(t, agent.AddVirtualCandidate(host, &localCandidatePacketConn{addr: host.addr()}))
		require.NoError(t, agent.AddVirtualCandidate(relay, &localCandidatePacketConn{addr: relay.addr()}))
		if !remoteFirst {
			addRemotes()
		}

		var pairs []string
		require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
			for _, p := range agent.checklist {
				pairs = append(pairs, p.Local.Address()+"-"+p.Remote.Address())
			}
		}))
		require.ElementsMatch(t, []string{
			"192.0.2.1-remote.local",
			"192.0.2.1-192.0.2.4",
			"192.0.2.2-192.0.2.4",
		}, pairs)

		require.NoError(t, agent.Close())
	}
}

func TestNominationSkipsExpiredPair(t *testing.T) {
	local := newHostLocal(t)
	expired := newCandidatePair(local, newHostRemote(t), true)
	expired.state = CandidatePairStateSucceeded
	expired.lastResponseReceivedAt.Store(time.Now().Add(-31 * time.Second))
	fallback := newCandidatePair(local, newSrflxRemote(t), true)
	fallback.state = CandidatePairStateSucceeded

	agent := &Agent{checklist: []*CandidatePair{expired, fallback}}
	sel := &controllingSelector{agent: agent}
	require.Same(t, fallback, sel.nominationCandidate())
	require.True(t, expired.consentRevoked)
}

func TestAgentPacedNomination(t *testing.T) {
	agent, err := NewAgent(WithNet(newStubNet(t)), WithCheckInterval(time.Hour), WithSrflxAcceptanceMinWait(time.Hour))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()

	local, slow, fast := newHostLocal(t), newSrflxRemote(t), newHostRemote(t)
	unreachable := newPrflxRemote(t)
	local.conn = &mockPacketConnWithCapture{}
	var pair *CandidatePair
	var sent time.Time
	require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
		agent.setRole(true)
		agent.updateConnectionState(ConnectionStateChecking)
		sel := agent.getSelector()
		check := func(remote Candidate) *CandidatePair {
			p := agent.addPair(local, remote)
			sel.ContactCandidates()
			req := agent.pendingBindingRequests[len(agent.pendingBindingRequests)-1]
			if remote == fast {
				// A preferred pair trickles in just before the response, but never answers.
				agent.addPair(local, unreachable).setPriorityOverride(math.MaxUint64)
			}
			sel.HandleSuccessResponse(&stun.Message{TransactionID: req.transactionID}, local, remote, remote.addrPort())

			return p
		}

		check(slow)
		assert.NotNil(t, agent.nominationTimer)
		pair = check(fast) // A better host pair must shorten the pending wait.
		sel.ContactCandidates()
		assert.Equal(t, uint64(1), agent.findPair(local, unreachable).RequestsSent())
		sent = agent.lastCheckSent
	}))

	require.Eventually(t, func() bool { return pair.RequestsSent() >= 2 }, time.Second, time.Millisecond)
	require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
		assert.GreaterOrEqual(t, agent.lastCheckSent.Sub(sent), 50*time.Millisecond)
		assert.False(t, pair.nominated)
		assert.Nil(t, agent.nominationTimer)
		agent.lastCheckSent = time.Now() // Simulate agent tick immediately after nomination.
		agent.getSelector().ContactCandidates()
		if assert.Len(t, agent.pendingBindingRequests, 2) {
			assert.False(t, agent.pendingBindingRequests[0].isUseCandidate)
			assert.True(t, agent.pendingBindingRequests[1].isUseCandidate)
		}
	}))
}

func TestAddRemoteCandidateStoresCandidatesIndependentlyOfNetworkTypes(t *testing.T) {
	defer test.CheckRoutines(t)()
	agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
	agent, err := NewAgent()
	require.NoError(t, err)
	gatherAndCollectCandidates(t, agent, agentGatherOptions...)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	tcpCandidate, err := UnmarshalCandidate("1052353102 1 tcp 1675624447 192.0.2.1 8080 typ host tcptype passive")
	require.NoError(t, err)
	require.NoError(t, agent.AddRemoteCandidate(tcpCandidate))

	udpCandidate, err := UnmarshalCandidate("1052353102 1 udp 1675624447 192.0.2.2 8080 typ host")
	require.NoError(t, err)
	require.NoError(t, agent.AddRemoteCandidate(udpCandidate))

	require.Eventually(t, func() bool {
		actual, err := agent.GetRemoteCandidates()
		if err != nil {
			return false
		}

		if len(actual) != 2 {
			return false
		}

		var hasUDP, hasTCP bool
		for _, c := range actual {
			if c.Address() == udpCandidate.Address() {
				hasUDP = true
			}
			if c.Address() == tcpCandidate.Address() {
				hasTCP = true
			}
		}

		return hasUDP && hasTCP
	}, time.Second, 10*time.Millisecond)
}

// Assert that Agent on startup sends message, and doesn't wait for connectivityTicker to fire
// https://github.com/pion/ice/issues/15
func TestConnectivityOnStartup(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	// Create a network with two interfaces
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: logging.NewDefaultLoggerFactory()})
	require.NoError(t, err)

	net0, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.1"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net0))

	net1, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.2"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net1))

	require.NoError(t, wan.Start())

	aNotifier, aConnected := onConnected()
	bNotifier, bConnected := onConnected()

	KeepaliveInterval := time.Hour
	cfg0GatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	cfg0 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net0), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(KeepaliveInterval)}

	aAgent, err := NewAgent(cfg0...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, aAgent.Close())
	}()
	require.NoError(t, aAgent.OnConnectionStateChange(aNotifier))
	cfg1GatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	cfg1 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net1), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(KeepaliveInterval)}

	bAgent, err := NewAgent(cfg1...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()
	require.NoError(t, bAgent.OnConnectionStateChange(bNotifier))

	func(aAgent, bAgent *Agent) (*Conn, *Conn) {
		gatherAndExchangeCandidates(t, aAgent, bAgent, cfg0GatherOptions, cfg1GatherOptions)

		// Manual signaling
		aUfrag, aPwd, err := aAgent.GetLocalUserCredentials()
		require.NoError(t, err)

		bUfrag, bPwd, err := bAgent.GetLocalUserCredentials()
		require.NoError(t, err)

		accepted := make(chan struct{})
		accepting := make(chan struct{})
		var aConn *Conn

		origHdlr := aAgent.onConnectionStateChangeHdlr.Load()
		if origHdlr != nil {
			defer require.NoError(t, aAgent.OnConnectionStateChange(origHdlr.(func(ConnectionState)))) //nolint:forcetypeassert
		}
		require.NoError(t, aAgent.OnConnectionStateChange(func(s ConnectionState) {
			if s == ConnectionStateChecking {
				close(accepting)
			}
			if origHdlr != nil {
				origHdlr.(func(ConnectionState))(s) //nolint:forcetypeassert
			}
		}))

		go func() {
			var acceptErr error
			aConn, acceptErr = aAgent.Accept(context.TODO(), bUfrag, bPwd)
			require.NoError(t, acceptErr)
			close(accepted)
		}()

		<-accepting

		bConn, err := bAgent.Dial(context.TODO(), aUfrag, aPwd)
		require.NoError(t, err)

		// Ensure accepted
		<-accepted

		return aConn, bConn
	}(aAgent, bAgent)

	// Ensure pair selected
	// Note: this assumes ConnectionStateConnected is thrown after selecting the final pair
	<-aConnected
	<-bConnected

	require.NoError(t, wan.Stop())
}

func TestConnectivityLite(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	stunServerURL := &stun.URI{Scheme: stun.SchemeTypeSTUN, Host: "1.2.3.4", Port: 3478, Proto: stun.ProtoTypeUDP}

	fullAgentNATType := &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent}
	liteAgentNATType := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
	vent, err := buildVNet(fullAgentNATType, liteAgentNATType)
	require.NoError(t, err, "should succeed")
	defer vent.close()

	aNotifier, aConnected := onConnected()
	bNotifier, bConnected := onConnected()
	cfg0GatherOptions := []GatherOption{WithURLs([]*stun.URI{stunServerURL}), WithNetworkTypes(supportedNetworkTypes())}
	cfg0 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(vent.net0)}

	aAgent, err := NewAgent(cfg0...)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, aAgent.Close())
	}()
	require.NoError(t, aAgent.OnConnectionStateChange(aNotifier))
	cfg1GatherOptions := []GatherOption{
		WithURLs([]*stun.URI{}),
		WithCandidateTypes([]CandidateType{CandidateTypeHost}),
		WithNetworkTypes(supportedNetworkTypes()),
	}
	cfg1 := []AgentOption{
		WithICELite(true),
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithNet(vent.net1),
		WithAddressRewriteRules(AddressRewriteRule{External: []string{vnetGlobalIPB}, AsCandidateType: CandidateTypeHost}),
	}

	bAgent, err := NewAgent(cfg1...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()
	require.NoError(t, bAgent.OnConnectionStateChange(bNotifier))

	connectWithVNet(t, bAgent, aAgent, cfg1GatherOptions, cfg0GatherOptions)

	// Ensure pair selected
	// Note: this assumes ConnectionStateConnected is thrown after selecting the final pair
	<-aConnected
	<-bConnected
}

// TestLiteAgentDoesNotSendConnectivityChecks verifies that an ICE-lite agent
// responds to checks from a full agent without originating checks itself.
func TestLiteAgentDoesNotSendConnectivityChecks(t *testing.T) {
	defer test.CheckRoutines(t)()

	fullAgentNATType := &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent}
	liteAgentNATType := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
	virtualNet, err := buildVNet(fullAgentNATType, liteAgentNATType)
	require.NoError(t, err)
	defer virtualNet.close()
	fullAgentGatherOptions := []GatherOption{WithURLs([]*stun.URI{{Scheme: stun.SchemeTypeSTUN, Host: vnetSTUNServerIP, Port: vnetSTUNServerPort, Proto: stun.ProtoTypeUDP}}), WithNetworkTypes(supportedNetworkTypes())}
	fullAgent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(virtualNet.net0))
	require.NoError(t, err)

	defer func() { require.NoError(t, fullAgent.Close()) }()
	liteAgentGatherOptions := []GatherOption{
		WithCandidateTypes([]CandidateType{CandidateTypeHost}),
		WithNetworkTypes(supportedNetworkTypes()),
	}
	liteAgent, err := NewAgent(
		WithICELite(true),
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithNet(virtualNet.net1),
		WithAddressRewriteRules(AddressRewriteRule{External: []string{vnetGlobalIPB}, AsCandidateType: CandidateTypeHost}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, liteAgent.Close()) }()

	gatherAndExchangeCandidates(t, fullAgent, liteAgent, fullAgentGatherOptions, liteAgentGatherOptions)

	fullUfrag, fullPwd, err := fullAgent.GetLocalUserCredentials()
	require.NoError(t, err)
	liteUfrag, litePwd, err := liteAgent.GetLocalUserCredentials()
	require.NoError(t, err)

	_, err = liteAgent.StartAccept(fullUfrag, fullPwd)
	require.NoError(t, err)
	_, err = fullAgent.StartDial(liteUfrag, litePwd)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, fullAgent.AwaitConnect(ctx))
	require.NoError(t, liteAgent.AwaitConnect(ctx))

	var fullRequestsSent, liteRequestsReceived, liteRequestsSent uint64
	for _, stats := range fullAgent.GetCandidatePairsStats() {
		fullRequestsSent += stats.RequestsSent
	}
	for _, stats := range liteAgent.GetCandidatePairsStats() {
		liteRequestsReceived += stats.RequestsReceived
		liteRequestsSent += stats.RequestsSent
	}

	require.NotZero(t, fullRequestsSent)
	require.NotZero(t, liteRequestsReceived)
	require.Zero(t, liteRequestsSent)
}

func TestInboundValidity(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()

	buildMsg := func(class stun.MessageClass, username, key string) *stun.Message {
		msg, err := stun.Build(stun.NewType(stun.MethodBinding, class), stun.TransactionID, stun.NewUsername(username), stun.NewShortTermIntegrity(key), stun.Fingerprint)
		require.NoError(t, err)

		return msg
	}

	remote := netip.MustParseAddrPort("172.17.0.3:999")
	hostConfig := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1}
	local, err := NewCandidateHost(&hostConfig)
	local.conn = &fakenet.MockPacketConn{}
	require.NoError(t, err)

	t.Run("Invalid Binding requests should be discarded", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		agent.handleInbound(buildMsg(stun.ClassRequest, "invalid", agent.localPwd), local, remote)
		require.Len(t, agent.remoteCandidates, 0)

		agent.handleInbound(buildMsg(stun.ClassRequest, agent.localUfrag+":"+agent.remoteUfrag, "Invalid"), local, remote)
		require.Len(t, agent.remoteCandidates, 0)
	})

	t.Run("Invalid Binding success responses should be discarded", func(t *testing.T) {
		a, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, a.Close())
		}()

		a.handleInbound(buildMsg(stun.ClassSuccessResponse, a.localUfrag+":"+a.remoteUfrag, "Invalid"), local, remote)
		require.Len(t, a.remoteCandidates, 0)
	})

	t.Run("Discard non-binding messages", func(t *testing.T) {
		a, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, a.Close())
		}()

		a.handleInbound(buildMsg(stun.ClassErrorResponse, a.localUfrag+":"+a.remoteUfrag, "Invalid"), local, remote)
		require.Len(t, a.remoteCandidates, 0)
	})

	t.Run("Valid bind request", func(t *testing.T) {
		a, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, a.Close())
		}()

		err = a.loop.Run(a.loop, func(_ context.Context) {
			a.selector = &controllingSelector{agent: a, log: a.log}
			// nolint: contextcheck
			a.handleInbound(buildMsg(stun.ClassRequest, a.localUfrag+":"+a.remoteUfrag, a.localPwd), local, remote)
			require.Len(t, a.remoteCandidates, 1)
		})

		require.NoError(t, err)
	})

	t.Run("Valid bind without fingerprint", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &controllingSelector{agent: agent, log: agent.log}
			msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), stun.NewShortTermIntegrity(agent.localPwd))
			require.NoError(t, err)

			// nolint: contextcheck
			agent.handleInbound(msg, local, remote)
			require.Len(t, agent.remoteCandidates, 1)
		}))
	})

	t.Run("Success with invalid TransactionID", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		hostConfig := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1}
		local, err := NewCandidateHost(&hostConfig)
		local.conn = &fakenet.MockPacketConn{}
		require.NoError(t, err)

		remote := netip.MustParseAddrPort("172.17.0.3:999")
		tID := [stun.TransactionIDSize]byte{}
		copy(tID[:], "ABC")
		msg, err := stun.Build(stun.BindingSuccess, stun.NewTransactionIDSetter(tID), stun.NewShortTermIntegrity(agent.remotePwd), stun.Fingerprint)
		require.NoError(t, err)

		agent.handleInbound(msg, local, remote)
		require.Len(t, agent.remoteCandidates, 0)
	})
}

func TestHandleInboundAdditionalCases(t *testing.T) {
	defer test.CheckRoutines(t)()

	newTestAgent := func(t *testing.T) *Agent {
		t.Helper()
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
		agent, err := NewAgent(WithNet(newStubNet(t)), WithMulticastDNSMode(MulticastDNSModeDisabled))
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)

		return agent
	}

	t.Run("Binding indication updates last received", func(t *testing.T) {
		agent := newTestAgent(t)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		local := newHostLocal(t)
		remoteConfig := &CandidateHostConfig{Network: "udp", Address: "192.0.2.1", Port: 4242, Component: 1}
		remoteCandidate, err := NewCandidateHost(remoteConfig)
		require.NoError(t, err)
		remoteAddr := remoteCandidate.addrPort()

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.addRemoteCandidate(remoteCandidate) //nolint:contextcheck
		}))

		msg, err := stun.Build(stun.NewType(stun.MethodBinding, stun.ClassIndication), stun.TransactionID, stun.Fingerprint)
		require.NoError(t, err)

		lastReceived := remoteCandidate.LastReceived()
		agent.handleInbound(msg, local, remoteAddr)
		require.False(t, remoteCandidate.LastReceived().IsZero())
		require.NotEqual(t, lastReceived, remoteCandidate.LastReceived())
	})

	t.Run("Role conflict prevents binding handling", func(t *testing.T) {
		agent := newTestAgent(t)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		local := newHostLocal(t)
		local.conn = &fakenet.MockPacketConn{}
		remote := netip.MustParseAddrPort("172.17.0.3:999")
		selector := &recordingSelector{}
		agent.selector = selector
		agent.isControlling.Store(true)

		msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), AttrControlling(agent.tieBreaker), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
		require.NoError(t, err)

		agent.handleInbound(msg, local, remote)

		require.False(t, selector.handledBindingRequest)
		require.True(t, agent.isControlling.Load())
	})

	t.Run("Invalid remote address is discarded", func(t *testing.T) {
		agent := newTestAgent(t)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		local := newHostLocal(t)
		msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
		require.NoError(t, err)

		agent.handleInbound(msg, local, netip.AddrPort{})
		require.Len(t, agent.remoteCandidates, 0)
	})

	t.Run("Nil local candidate is ignored", func(t *testing.T) {
		agent := newTestAgent(t)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
		require.NoError(t, err)

		remote := netip.MustParseAddrPort("172.17.0.3:999")
		agent.handleInbound(msg, nil, remote)
		require.Len(t, agent.remoteCandidates, 0)
	})

	t.Run("Success response for known transaction marks pair succeeded", func(t *testing.T) {
		agent := newTestAgent(t)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		local := newHostLocal(t)
		remoteConfig := &CandidateHostConfig{Network: "udp", Address: "192.0.2.2", Port: 5555, Component: 1}
		remoteCandidate, err := NewCandidateHost(remoteConfig)
		require.NoError(t, err)
		remoteAddr := remoteCandidate.addrPort()
		transactionID := stun.NewTransactionID()
		remotePwd := "remotekey"

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			agent.selector = &controllingSelector{agent: agent, log: agent.log}
			agent.selector.Start()
			agent.localCandidates[local.NetworkType()] = append(agent.localCandidates[local.NetworkType()], local)
			agent.addRemoteCandidate(remoteCandidate) //nolint:contextcheck
			agent.pendingBindingRequests = []bindingRequest{{timestamp: time.Now(), transactionID: transactionID, source: local.addrPort(), destination: remoteAddr, networkType: remoteCandidate.NetworkType()}}
			agent.remotePwd = remotePwd
		}))

		msg, err := stun.Build(stun.BindingSuccess, stun.NewTransactionIDSetter(transactionID), stun.NewShortTermIntegrity(remotePwd), stun.Fingerprint)
		require.NoError(t, err)

		agent.handleInbound(msg, local, remoteAddr)

		pair := agent.findPair(local, remoteCandidate)
		require.NotNil(t, pair)
		require.Equal(t, CandidatePairStateSucceeded, pair.state)
		require.Empty(t, agent.pendingBindingRequests)
	})

	t.Run("Binding request from blocked prflx address is discarded", func(t *testing.T) {
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
		agent, err := NewAgent(
			WithNet(newStubNet(t)),
			WithMulticastDNSMode(MulticastDNSModeDisabled),
			WithRemoteIPFilter(func(ip net.IP) bool {
				return !ip.Equal(net.IPv4(172, 17, 0, 44))
			}),
		)
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		local := newHostLocal(t)
		selector := &recordingSelector{}
		agent.selector = selector

		msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
		require.NoError(t, err)

		remote := netip.AddrPortFrom(netip.AddrFrom4([4]byte{172, 17, 0, 44}), 9999)
		agent.handleInbound(msg, local, remote)

		require.False(t, selector.handledBindingRequest)
		require.Len(t, agent.remoteCandidates, 0)
	})

	t.Run("Binding request prflx filter is called once", func(t *testing.T) {
		filterCalls := 0
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
		agent, err := NewAgent(
			WithNet(newStubNet(t)),
			WithMulticastDNSMode(MulticastDNSModeDisabled),
			WithRemoteIPFilter(func(net.IP) bool {
				filterCalls++

				return filterCalls > 1
			}),
		)
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		local := newHostLocal(t)
		selector := &recordingSelector{}
		agent.selector = selector

		msg, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), stun.NewShortTermIntegrity(agent.localPwd), stun.Fingerprint)
		require.NoError(t, err)

		remote := &net.UDPAddr{IP: net.IPv4(172, 17, 0, 45), Port: 9999}
		agent.handleInbound(msg, local, remote.AddrPort())

		require.Equal(t, 1, filterCalls)
		require.False(t, selector.handledBindingRequest)
		require.Len(t, agent.remoteCandidates, 0)
	})
}

func TestInvalidAgentStarts(t *testing.T) {
	defer test.CheckRoutines(t)()

	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	ctx := context.Background()
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	_, err = agent.Dial(ctx, "", "bar")
	require.ErrorIs(t, ErrRemoteUfragEmpty, err)

	_, err = agent.Dial(ctx, "foo", "")
	require.ErrorIs(t, ErrRemotePwdEmpty, err)

	_, err = agent.Dial(ctx, "foo", "bar")
	require.ErrorIs(t, ErrCanceledByCaller, err)

	_, err = agent.Dial(ctx, "foo", "bar")
	require.ErrorIs(t, ErrMultipleStart, err)
}

// Assert that Agent emits Connecting/Connected/Disconnected/Failed/Closed messages.
func TestConnectionStateCallback(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 5).Stop()

	disconnectedDuration := time.Second
	failedDuration := time.Second
	KeepaliveInterval := time.Duration(0)
	cfgGatherOptions := []GatherOption{WithURLs([]*stun.URI{}), WithNetworkTypes(supportedNetworkTypes())}
	cfg := []AgentOption{WithDisconnectedTimeout(disconnectedDuration), WithFailedTimeout(failedDuration), WithKeepaliveInterval(KeepaliveInterval), WithInterfaceFilter(problematicNetworkInterfaces)}

	isClosed := make(chan any)

	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		select {
		case <-isClosed:
			return
		default:
		}
		require.NoError(t, aAgent.Close())
	}()

	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		select {
		case <-isClosed:
			return
		default:
		}
		require.NoError(t, bAgent.Close())
	}()

	isChecking := make(chan any)
	isConnected := make(chan any)
	isDisconnected := make(chan any)
	isFailed := make(chan any)
	err = aAgent.OnConnectionStateChange(func(c ConnectionState) {
		switch c {
		case ConnectionStateChecking:
			close(isChecking)
		case ConnectionStateConnected:
			close(isConnected)
		case ConnectionStateDisconnected:
			close(isDisconnected)
		case ConnectionStateFailed:
			close(isFailed)
		case ConnectionStateClosed:
			close(isClosed)
		default:
		}
	})
	require.NoError(t, err)

	connect(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)

	<-isChecking
	<-isConnected
	// Stop the peer so consent responses cannot keep the connection alive.
	require.NoError(t, bAgent.Close())
	<-isDisconnected
	<-isFailed

	require.NoError(t, aAgent.Close())
	require.NoError(t, bAgent.Close())

	<-isClosed
}

func TestInvalidGather(t *testing.T) {
	t.Run("Gather with no OnCandidate should error", func(t *testing.T) {
		a, err := NewAgent()
		require.NoError(t, err)
		defer func() {
			require.NoError(t, a.Close())
		}()

		err = a.Gather()
		require.ErrorIs(t, ErrNoOnCandidateHandler, err)
	})
}

func TestCandidatePairsStats(t *testing.T) { //nolint:cyclop,gocyclo
	defer test.CheckRoutines(t)()

	// Avoid deadlocks?
	defer test.TimeOut(1 * time.Second).Stop()

	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	hostConfig := &CandidateHostConfig{Network: "udp", Address: "192.168.1.1", Port: 19216, Component: 1}
	hostLocal, err := NewCandidateHost(hostConfig)
	require.NoError(t, err)

	relayConfig := &CandidateRelayConfig{Network: "udp", Address: "1.2.3.4", Port: 2340, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43210"}}}
	relayRemote, err := NewCandidateRelay(relayConfig)
	require.NoError(t, err)

	srflxConfig := &CandidateServerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19218, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43212"}}}
	srflxRemote, err := NewCandidateServerReflexive(srflxConfig)
	require.NoError(t, err)

	prflxConfig := &CandidatePeerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19217, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43211"}}}
	prflxRemote, err := NewCandidatePeerReflexive(prflxConfig)
	require.NoError(t, err)

	hostConfig = &CandidateHostConfig{Network: "udp", Address: "1.2.3.5", Port: 12350, Component: 1}
	hostRemote, err := NewCandidateHost(hostConfig)
	require.NoError(t, err)

	for _, remote := range []Candidate{relayRemote, srflxRemote, prflxRemote, hostRemote} {
		p := agent.findPair(hostLocal, remote)

		if p == nil {
			p = agent.addPair(hostLocal, remote)
		}
		p.UpdateRequestReceived()
		p.UpdateRequestSent()
		p.UpdateResponseSent()
		p.UpdateRoundTripTime(time.Second)

		p.UpdatePacketSent(100)
		p.UpdatePacketReceived(200)
	}

	p := agent.findPair(hostLocal, prflxRemote)
	p.state = CandidatePairStateFailed

	for i := 1; i < 10; i++ {
		p.UpdateRoundTripTime(time.Duration(i+1) * time.Second)
	}

	stats := agent.GetCandidatePairsStats()
	require.Len(t, stats, 4)

	var relayPairStat, srflxPairStat, prflxPairStat, hostPairStat CandidatePairStats

	for _, cps := range stats {
		require.Equal(t, cps.LocalCandidateID, hostLocal.ID())
		switch cps.RemoteCandidateID {
		case relayRemote.ID():
			relayPairStat = cps
		case srflxRemote.ID():
			srflxPairStat = cps
		case prflxRemote.ID():
			prflxPairStat = cps
		case hostRemote.ID():
			hostPairStat = cps
		default:
			t.Fatal("invalid remote candidate ID") //nolint
		}

		require.False(t, cps.FirstRequestTimestamp.IsZero())
		require.False(t, cps.LastRequestTimestamp.IsZero())
		require.False(t, cps.FirstResponseTimestamp.IsZero())
		require.False(t, cps.LastResponseTimestamp.IsZero())
		require.False(t, cps.FirstRequestReceivedTimestamp.IsZero())
		require.False(t, cps.LastRequestReceivedTimestamp.IsZero())

		require.Equal(t, uint64(1), cps.PacketsSent)
		require.Equal(t, uint64(1), cps.PacketsReceived)
		require.Equal(t, uint64(100), cps.BytesSent)
		require.Equal(t, uint64(200), cps.BytesReceived)
		require.False(t, cps.LastPacketSentTimestamp.IsZero())
		require.False(t, cps.LastPacketReceivedTimestamp.IsZero())
	}

	require.Equal(t, relayPairStat.RemoteCandidateID, relayRemote.ID())
	require.Equal(t, srflxPairStat.RemoteCandidateID, srflxRemote.ID())
	require.Equal(t, prflxPairStat.RemoteCandidateID, prflxRemote.ID())
	require.Equal(t, hostPairStat.RemoteCandidateID, hostRemote.ID())
	require.Equal(t, prflxPairStat.State, CandidatePairStateFailed)

	require.Equal(t, float64(10), prflxPairStat.CurrentRoundTripTime)
	require.Equal(t, float64(55), prflxPairStat.TotalRoundTripTime)
	require.Equal(t, uint64(10), prflxPairStat.ResponsesReceived)
}

func TestSelectedCandidatePairStats(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()

	// Avoid deadlocks?
	defer test.TimeOut(1 * time.Second).Stop()

	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	hostConfig := &CandidateHostConfig{Network: "udp", Address: "192.168.1.1", Port: 19216, Component: 1}
	hostLocal, err := NewCandidateHost(hostConfig)
	require.NoError(t, err)

	srflxConfig := &CandidateServerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19218, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43212"}}}
	srflxRemote, err := NewCandidateServerReflexive(srflxConfig)
	require.NoError(t, err)

	// no selected pair, should return not available
	_, ok := agent.GetSelectedCandidatePairStats()
	require.False(t, ok)

	// add pair and populate some RTT stats
	candidatePair := agent.findPair(hostLocal, srflxRemote)
	if candidatePair == nil {
		agent.addPair(hostLocal, srflxRemote)
		candidatePair = agent.findPair(hostLocal, srflxRemote)
	}
	for i := range 10 {
		candidatePair.UpdateRoundTripTime(time.Duration(i+1) * time.Second)
	}

	candidatePair.UpdatePacketSent(150)
	candidatePair.UpdatePacketReceived(250)

	// set the pair as selected
	agent.setSelectedPair(candidatePair)

	stats, ok := agent.GetSelectedCandidatePairStats()
	require.True(t, ok)

	require.Equal(t, stats.LocalCandidateID, hostLocal.ID())
	require.Equal(t, stats.RemoteCandidateID, srflxRemote.ID())
	require.Equal(t, float64(10), stats.CurrentRoundTripTime)
	require.Equal(t, float64(55), stats.TotalRoundTripTime)
	require.Equal(t, uint64(10), stats.ResponsesReceived)

	require.Equal(t, uint64(1), stats.PacketsSent)
	require.Equal(t, uint64(1), stats.PacketsReceived)
	require.Equal(t, uint64(150), stats.BytesSent)
	require.Equal(t, uint64(250), stats.BytesReceived)
	require.False(t, stats.LastPacketSentTimestamp.IsZero())
	require.False(t, stats.LastPacketReceivedTimestamp.IsZero())
}

func TestLocalCandidateStats(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()

	// Avoid deadlocks?
	defer test.TimeOut(1 * time.Second).Stop()

	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	hostConfig := &CandidateHostConfig{Network: "udp", Address: "192.168.1.1", Port: 19216, Component: 1}
	hostLocal, err := NewCandidateHost(hostConfig)
	require.NoError(t, err)

	srflxConfig := &CandidateServerReflexiveConfig{Network: "udp", Address: "192.168.1.1", Port: 19217, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43212"}}}
	srflxLocal, err := NewCandidateServerReflexive(srflxConfig)
	require.NoError(t, err)

	agent.localCandidates[NetworkTypeUDP4] = []Candidate{hostLocal, srflxLocal}

	localStats := agent.GetLocalCandidatesStats()
	require.Len(t, localStats, 2)

	var hostLocalStat, srflxLocalStat CandidateStats
	for _, stats := range localStats {
		var candidate Candidate
		switch stats.ID {
		case hostLocal.ID():
			hostLocalStat = stats
			candidate = hostLocal
		case srflxLocal.ID():
			srflxLocalStat = stats
			candidate = srflxLocal
		default:
			t.Fatal("invalid local candidate ID") // nolint
		}

		require.Equal(t, stats.CandidateType, candidate.Type())
		require.Equal(t, stats.Priority, candidate.Priority())
		require.Equal(t, stats.IP, candidate.Address())
	}

	require.Equal(t, hostLocalStat.ID, hostLocal.ID())
	require.Equal(t, srflxLocalStat.ID, srflxLocal.ID())
}

func TestRemoteCandidateStats(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()

	// Avoid deadlocks?
	defer test.TimeOut(1 * time.Second).Stop()

	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	relayConfig := &CandidateRelayConfig{Network: "udp", Address: "1.2.3.4", Port: 12340, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43210"}}}
	relayRemote, err := NewCandidateRelay(relayConfig)
	require.NoError(t, err)

	srflxConfig := &CandidateServerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19218, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43212"}}}
	srflxRemote, err := NewCandidateServerReflexive(srflxConfig)
	require.NoError(t, err)

	prflxConfig := &CandidatePeerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19217, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43211"}}}
	prflxRemote, err := NewCandidatePeerReflexive(prflxConfig)
	require.NoError(t, err)

	hostConfig := &CandidateHostConfig{Network: "udp", Address: "1.2.3.5", Port: 12350, Component: 1}
	hostRemote, err := NewCandidateHost(hostConfig)
	require.NoError(t, err)

	agent.remoteCandidates[NetworkTypeUDP4] = []Candidate{relayRemote, srflxRemote, prflxRemote, hostRemote}

	remoteStats := agent.GetRemoteCandidatesStats()
	require.Len(t, remoteStats, 4)
	var relayRemoteStat, srflxRemoteStat, prflxRemoteStat, hostRemoteStat CandidateStats
	for _, stats := range remoteStats {
		var candidate Candidate
		switch stats.ID {
		case relayRemote.ID():
			relayRemoteStat = stats
			candidate = relayRemote
		case srflxRemote.ID():
			srflxRemoteStat = stats
			candidate = srflxRemote
		case prflxRemote.ID():
			prflxRemoteStat = stats
			candidate = prflxRemote
		case hostRemote.ID():
			hostRemoteStat = stats
			candidate = hostRemote
		default:
			t.Fatal("invalid remote candidate ID") // nolint
		}

		require.Equal(t, stats.CandidateType, candidate.Type())
		require.Equal(t, stats.Priority, candidate.Priority())
		require.Equal(t, stats.IP, candidate.Address())
	}

	require.Equal(t, relayRemoteStat.ID, relayRemote.ID())
	require.Equal(t, srflxRemoteStat.ID, srflxRemote.ID())
	require.Equal(t, prflxRemoteStat.ID, prflxRemote.ID())
	require.Equal(t, hostRemoteStat.ID, hostRemote.ID())
}

func TestBindingRequestTimeout(t *testing.T) {
	defer test.CheckRoutines(t)()

	const expectedRemovalCount = 2

	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	now := time.Now()
	agent.pendingBindingRequests = append(agent.pendingBindingRequests, bindingRequest{
		timestamp: now, // Valid
	})
	agent.pendingBindingRequests = append(agent.pendingBindingRequests, bindingRequest{
		timestamp: now.Add(-3900 * time.Millisecond), // Valid
	})
	agent.pendingBindingRequests = append(agent.pendingBindingRequests, bindingRequest{
		timestamp: now.Add(-4100 * time.Millisecond), // Invalid
	})
	agent.pendingBindingRequests = append(agent.pendingBindingRequests, bindingRequest{
		timestamp: now.Add(-75 * time.Hour), // Invalid
	})

	agent.invalidatePendingBindingRequests(now)

	require.Equal(t, expectedRemovalCount, len(agent.pendingBindingRequests), "Binding invalidation due to timeout did not remove the correct number of binding requests")
}

// TestAgentCredentials checks if local username fragments and passwords (if set) meet RFC standard
// and ensure it's backwards compatible with previous versions of the pion/ice.
func TestAgentCredentials(t *testing.T) {
	defer test.CheckRoutines(t)()

	// Make sure to pass Travis check by disabling the logs
	log := logging.NewDefaultLoggerFactory()
	log.DefaultLogLevel = logging.LogLevelDisabled

	// Agent should not require any of the usernames and password to be set
	// If set, they should follow the default 16/128 bits random number generator strategy

	agent, err := NewAgent(WithLoggerFactory(log))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()
	require.NoError(t, agent.OnCandidate(func(Candidate) {}))
	require.NoError(t, agent.Gather(WithCandidateTypes(nil)))
	require.GreaterOrEqual(t, len([]rune(agent.localUfrag)), minLenUFrag)
	require.GreaterOrEqual(t, len([]rune(agent.localPwd)), minLenPwd)
	require.ErrorIs(t, agent.Gather(WithLocalCredentials("xx", "")), ErrLocalUfragInsufficientBits)
	require.ErrorIs(t, agent.Gather(WithLocalCredentials("", "xxxxxx")), ErrLocalPwdInsufficientBits)
}

// Assert that Agent on Failure deletes all existing candidates
// User can then do an ICE Restart to bring agent back.
func TestConnectionStateFailedDeleteAllCandidates(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 5).Stop()

	oneSecond := time.Second
	KeepaliveInterval := time.Duration(0)
	cfgGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	cfg := []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond), WithKeepaliveInterval(KeepaliveInterval)}

	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, aAgent.Close())
	}()

	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()

	isFailed := make(chan any)
	require.NoError(t, aAgent.OnConnectionStateChange(func(c ConnectionState) {
		if c == ConnectionStateFailed {
			close(isFailed)
		}
	}))

	connect(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)
	// Stop the peer so consent responses cannot keep the connection alive.
	require.NoError(t, bAgent.Close())
	<-isFailed

	done := make(chan struct{})
	require.NoError(t, aAgent.loop.Run(context.Background(), func(context.Context) {
		require.Equal(t, len(aAgent.remoteCandidates), 0)
		require.Equal(t, len(aAgent.localCandidates), 0)
		close(done)
	}))
	<-done
}

// Assert that the ICE Agent can go directly from Connecting -> Failed on both sides.
func TestConnectionStateConnectingToFailed(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 5).Stop()

	oneSecond := time.Second
	KeepaliveInterval := time.Duration(0)

	cfg := []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond), WithKeepaliveInterval(KeepaliveInterval)}
	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, aAgent.Close())
	}()

	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()

	var isFailed sync.WaitGroup
	var isChecking sync.WaitGroup

	isFailed.Add(2)
	isChecking.Add(2)

	connectionStateCheck := func(c ConnectionState) {
		switch c {
		case ConnectionStateFailed:
			isFailed.Done()
		case ConnectionStateChecking:
			isChecking.Done()
		case ConnectionStateCompleted:
			t.Errorf("Unexpected ConnectionState: %v", c) //nolint
		default:
		}
	}

	require.NoError(t, aAgent.OnConnectionStateChange(connectionStateCheck))
	require.NoError(t, bAgent.OnConnectionStateChange(connectionStateCheck))

	go func() {
		_, err := aAgent.Accept(context.TODO(), "InvalidFrag", "InvalidPwd")
		require.Error(t, err)
	}()

	go func() {
		_, err := bAgent.Dial(context.TODO(), "InvalidFrag", "InvalidPwd")
		require.Error(t, err)
	}()

	isChecking.Wait()
	isFailed.Wait()
}

func TestAgentRestart(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	oneSecond := time.Second

	t.Run("Restart During Gather", func(t *testing.T) {
		connA, connB := pipe(t, []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond)})
		defer closePipe(t, connA, connB)

		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, connB.agent.OnConnectionStateChange(func(c ConnectionState) {
			if c == ConnectionStateFailed || c == ConnectionStateDisconnected {
				cancel()
			}
		}))

		connA.agent.gatheringState = GatheringStateGathering
		require.NoError(t, connA.agent.Gather(WithLocalCredentials("", "")))

		<-ctx.Done()
	})

	t.Run("Restart When Closed", func(t *testing.T) {
		agent, err := NewAgent()
		require.NoError(t, err)
		require.NoError(t, agent.Close())

		require.Equal(t, ErrClosed, agent.Gather(WithLocalCredentials("", "")))
	})

	t.Run("Restart One Side", func(t *testing.T) {
		connA, connB := pipe(t, []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond)})
		defer closePipe(t, connA, connB)

		ctx, cancel := context.WithCancel(context.Background())
		require.NoError(t, connB.agent.OnConnectionStateChange(func(c ConnectionState) {
			if c == ConnectionStateFailed || c == ConnectionStateDisconnected {
				cancel()
			}
		}))
		require.NoError(t, connA.agent.Gather(WithLocalCredentials("", "")))

		<-ctx.Done()
	})

	t.Run("Restart Both Sides", func(t *testing.T) {
		// Get all addresses of candidates concatenated
		generateCandidateAddressStrings := func(candidates []Candidate) (out string) {
			for _, c := range candidates {
				out += c.Address() + ":"
				out += strconv.Itoa(c.Port())
			}

			return
		}

		candidateHasGeneration := func(generation uint64, candidate Candidate) {
			genString := strconv.FormatUint(generation, 10)
			ext, ok := candidate.GetExtension("generation")

			require.True(t, ok)
			require.Equal(t, genString, ext.Value)
		}

		// Store the original candidates, confirm that after we reconnect we have new pairs
		connA, connB := pipe(t, []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond)})
		defer closePipe(t, connA, connB)

		aFirstGeneration := connA.agent.gatherGeneration
		bFirstGeneration := connB.agent.gatherGeneration
		require.Zero(t, aFirstGeneration)

		connAFirstCandidates, err := connA.agent.GetLocalCandidates()
		require.NoError(t, err)
		connBFirstCandidates, err := connB.agent.GetLocalCandidates()
		require.NoError(t, err)

		candidateHasGeneration(aFirstGeneration, connAFirstCandidates[0])
		candidateHasGeneration(bFirstGeneration, connBFirstCandidates[0])

		aNotifier, aConnected := onConnected()
		require.NoError(t, connA.agent.OnConnectionStateChange(aNotifier))

		bNotifier, bConnected := onConnected()
		require.NoError(t, connB.agent.OnConnectionStateChange(bNotifier))

		// Restart and Re-Signal
		restart := []GatherOption{WithLocalCredentials("", "")}
		gatherAndExchangeCandidates(t, connA.agent, connB.agent, restart, restart)

		// Changed credentials start a new generation
		require.Equal(t, uint64(1), connA.agent.gatherGeneration)

		// Exchange Candidates and Credentials
		ufrag, pwd, err := connB.agent.GetLocalUserCredentials()
		require.NoError(t, err)
		require.NoError(t, connA.agent.SetRemoteCredentials(ufrag, pwd))

		ufrag, pwd, err = connA.agent.GetLocalUserCredentials()
		require.NoError(t, err)
		require.NoError(t, connB.agent.SetRemoteCredentials(ufrag, pwd))

		// Wait until both have gone back to connected
		<-aConnected
		<-bConnected

		connASecondCandidates, err := connA.agent.GetLocalCandidates()
		require.NoError(t, err)
		connBSecondCandidates, err := connB.agent.GetLocalCandidates()
		require.NoError(t, err)

		candidateHasGeneration(connA.agent.gatherGeneration, connASecondCandidates[0])
		candidateHasGeneration(connB.agent.gatherGeneration, connBSecondCandidates[0])

		// Assert that we have new candidates each time
		aFirstCandidatesString := generateCandidateAddressStrings(connAFirstCandidates)
		aSecondCandidatesString := generateCandidateAddressStrings(connASecondCandidates)
		bFirstCandidatesString := generateCandidateAddressStrings(connBFirstCandidates)
		bSecondCandidatesString := generateCandidateAddressStrings(connBSecondCandidates)
		require.NotEqual(t, aFirstCandidatesString, aSecondCandidatesString)
		require.NotEqual(t, bFirstCandidatesString, bSecondCandidatesString)
	})
}

func TestGetRemoteCredentials(t *testing.T) {
	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	agent.remoteUfrag = "remoteUfrag"
	agent.remotePwd = "remotePwd"

	actualUfrag, actualPwd, err := agent.GetRemoteUserCredentials()
	require.NoError(t, err)

	require.Equal(t, actualUfrag, agent.remoteUfrag)
	require.Equal(t, actualPwd, agent.remotePwd)
}

func TestGetRemoteCandidates(t *testing.T) {
	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	expectedCandidates := []Candidate{}

	for i := range 5 {
		cfg := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 1000 + i, Component: 1}

		cand, errCand := NewCandidateHost(&cfg)
		require.NoError(t, errCand)

		expectedCandidates = append(expectedCandidates, cand)

		agent.addRemoteCandidate(cand)
	}

	actualCandidates, err := agent.GetRemoteCandidates()
	require.NoError(t, err)
	require.ElementsMatch(t, expectedCandidates, actualCandidates)
}

func TestRemoteIPFilterInAddRemoteCandidate(t *testing.T) {
	agent, err := NewAgent(WithRemoteIPFilter(func(ip net.IP) (keep bool) {
		return !ip.Equal(net.IPv4(203, 0, 113, 9))
	}))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	blocked, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "203.0.113.9", Port: 40000, Component: 1})
	require.NoError(t, err)

	allowed, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "198.51.100.10", Port: 40001, Component: 1})
	require.NoError(t, err)

	agent.addRemoteCandidate(blocked)
	agent.addRemoteCandidate(allowed)

	actual, err := agent.GetRemoteCandidates()
	require.NoError(t, err)
	require.Len(t, actual, 1)
	require.Equal(t, allowed.Address(), actual[0].Address())
}

func TestAddRemoteCandidateHonorsRemoteIPFilter(t *testing.T) {
	agent, err := NewAgent(WithRemoteIPFilter(func(ip net.IP) (keep bool) {
		return !ip.Equal(net.IPv4(203, 0, 113, 11))
	}))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	blocked, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "203.0.113.11", Port: 41000, Component: 1})
	require.NoError(t, err)

	allowed, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "198.51.100.12", Port: 41001, Component: 1})
	require.NoError(t, err)

	require.NoError(t, agent.AddRemoteCandidate(blocked))
	require.NoError(t, agent.AddRemoteCandidate(allowed))

	require.Eventually(t, func() bool {
		actual, err := agent.GetRemoteCandidates()
		if err != nil {
			return false
		}

		return len(actual) == 1 && actual[0].Address() == allowed.Address()
	}, time.Second, 10*time.Millisecond)
}

func TestAddVirtualCandidateRegistersExternalRelay(t *testing.T) {
	agentGatherOptions := []GatherOption{WithCandidateTypes([]CandidateType{})}
	agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()

	gatheringComplete := make(chan struct{})
	candidates := make(chan Candidate, 1)
	require.NoError(t, agent.OnCandidate(func(candidate Candidate) {
		if candidate == nil {
			close(gatheringComplete)

			return
		}
		candidates <- candidate
	}))

	candidate, err := NewCandidateRelay(&CandidateRelayConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.10", Port: 5000, Component: ComponentRTP, RelayProtocol: "custom"})
	require.NoError(t, err)
	packetConn := &localCandidatePacketConn{addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 5000}}

	require.NoError(t, agent.AddVirtualCandidate(candidate, packetConn))
	localCandidates, err := agent.GetLocalCandidates()
	require.NoError(t, err)
	require.Len(t, localCandidates, 1)
	relayCandidate, ok := localCandidates[0].(*CandidateRelay)
	require.True(t, ok)
	require.Equal(t, "custom", relayCandidate.RelayProtocol())

	select {
	case got := <-candidates:
		require.Equal(t, candidate, got)
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for local candidate callback")
	}

	require.NoError(t, agent.Gather(agentGatherOptions...))
	select {
	case <-gatheringComplete:
	case <-time.After(time.Second):
		require.FailNow(t, "timed out waiting for gathering completion")
	}
}

func TestAddVirtualCandidateRejectsNilPacketConn(t *testing.T) {
	agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()

	candidate, err := NewCandidateRelay(&CandidateRelayConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.11", Port: 5001, Component: ComponentRTP})
	require.NoError(t, err)
	require.ErrorIs(t, agent.AddVirtualCandidate(candidate, nil), errCandidatePacketConnNil)
}

func TestAddVirtualCandidateRejectsDuplicateWithoutClosing(t *testing.T) {
	agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()

	require.NoError(t, agent.OnCandidate(func(Candidate) {}))
	var candidateCloseCount atomic.Int32
	candidate, err := NewCandidateRelay(&CandidateRelayConfig{
		Network:   NetworkTypeUDP4.String(),
		Address:   "192.0.2.12",
		Port:      5002,
		Component: ComponentRTP,
		OnClose: func() error {
			candidateCloseCount.Add(1)

			return nil
		},
	})
	require.NoError(t, err)
	packetConn := &localCandidatePacketConn{addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 12), Port: 5002}}

	require.NoError(t, agent.AddVirtualCandidate(candidate, packetConn))
	require.ErrorIs(t, agent.AddVirtualCandidate(candidate, packetConn), errDuplicateCandidate)
	require.Zero(t, candidateCloseCount.Load())
	require.Zero(t, packetConn.closeCount.Load())

	localCandidates, err := agent.GetLocalCandidates()
	require.NoError(t, err)
	require.Equal(t, []Candidate{candidate}, localCandidates)
}

func TestAddCandidateClosesDuplicate(t *testing.T) {
	agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()

	require.NoError(t, agent.OnCandidate(func(Candidate) {}))
	config := CandidateRelayConfig{Network: NetworkTypeUDP4.String(), Address: "192.0.2.13", Port: 5003, Component: ComponentRTP}
	first, err := NewCandidateRelay(&config)
	require.NoError(t, err)
	var duplicateCloseCount atomic.Int32
	config.OnClose = func() error {
		duplicateCloseCount.Add(1)

		return nil
	}
	duplicate, err := NewCandidateRelay(&config)
	require.NoError(t, err)
	firstConn := &localCandidatePacketConn{addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 13), Port: 5003}}
	duplicateConn := &localCandidatePacketConn{addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 13), Port: 5003}}

	require.NoError(t, agent.addCandidate(context.Background(), first, firstConn, nil, false))
	require.NoError(t, agent.addCandidate(context.Background(), duplicate, duplicateConn, nil, false))
	require.Equal(t, int32(1), duplicateCloseCount.Load())
	require.Equal(t, int32(1), duplicateConn.closeCount.Load())
}

func TestGetLocalCandidates(t *testing.T) {
	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	dummyConn := &net.UDPConn{}
	expectedCandidates := []Candidate{}

	for i := range 5 {
		cfg := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 1000 + i, Component: 1}

		cand, errCand := NewCandidateHost(&cfg)
		require.NoError(t, errCand)

		expectedCandidates = append(expectedCandidates, cand)

		err = agent.addCandidate(context.Background(), cand, dummyConn, nil, false)
		require.NoError(t, err)
	}

	actualCandidates, err := agent.GetLocalCandidates()
	require.NoError(t, err)
	require.ElementsMatch(t, expectedCandidates, actualCandidates)
}

func TestLiteLocalCandidatePrioritiesAreUnique(t *testing.T) {
	agent := &Agent{lite: true, localCandidates: make(map[NetworkType][]Candidate)}

	var previousPriority uint32
	for i := range 3 {
		candidate, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.0.2." + strconv.Itoa(i+1), Port: 10000 + i, Component: ComponentRTP})
		require.NoError(t, err)

		agent.setUniqueCandidatePriority(candidate)
		agent.localCandidates[candidate.NetworkType()] = append(agent.localCandidates[candidate.NetworkType()], candidate)

		if i == 0 {
			previousPriority = candidate.Priority()

			continue
		}

		require.Equal(t, previousPriority-(1<<16), candidate.Priority())
		previousPriority = candidate.Priority()
	}
}

func TestTCPLocalCandidatePrioritiesKeepDirectionPref(t *testing.T) {
	agent := &Agent{localCandidates: make(map[NetworkType][]Candidate), log: logging.NewDefaultLoggerFactory().NewLogger("ice")}

	priorities := make(map[uint32]struct{})
	for i := range maxTCPLocalPreferenceStep + 2 {
		candidate, err := NewCandidateHost(&CandidateHostConfig{
			Network:    tcp,
			Address:    "192.0.2." + strconv.Itoa(i+1),
			Port:       10000,
			Component:  ComponentRTP,
			Extensions: []CandidateExtension{{"tcptype", TCPTypePassive.String()}},
		})
		require.NoError(t, err)

		agent.setUniqueCandidatePriority(candidate)
		agent.localCandidates[candidate.NetworkType()] = append(agent.localCandidates[candidate.NetworkType()], candidate)

		require.Equal(t, uint16(4), candidate.LocalPreference()>>13, "direction pref of candidate %d", i)
		if i <= maxTCPLocalPreferenceStep {
			require.NotContains(t, priorities, candidate.Priority())
			priorities[candidate.Priority()] = struct{}{}
		}
	}
}

func TestLiteLocalCandidatePrioritiesDoNotDependOnGatherOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		network string
		tcpType TCPType
	}{
		{name: "UDP", network: "udp"},
		{name: "PassiveTCP", network: "tcp", tcpType: TCPTypePassive},
		{name: "ActiveTCP", network: "tcp", tcpType: TCPTypeActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newCandidate := func(address string) Candidate {
				candidate, err := NewCandidateHost(&CandidateHostConfig{
					Network:    tc.network,
					Address:    address,
					Port:       10000,
					Component:  ComponentRTP,
					Extensions: []CandidateExtension{{"tcptype", tc.tcpType.String()}},
				})
				require.NoError(t, err)

				return candidate
			}

			gather := func(addresses ...string) map[string]uint32 {
				agent := &Agent{lite: true, localCandidates: make(map[NetworkType][]Candidate)}
				priorities := make(map[string]uint32)
				for _, address := range addresses {
					candidate := newCandidate(address)
					agent.setUniqueCandidatePriority(candidate)
					agent.localCandidates[candidate.NetworkType()] = append(
						agent.localCandidates[candidate.NetworkType()], candidate,
					)
					priorities[address] = candidate.Priority()
				}

				return priorities
			}

			ipv4First := gather("192.0.2.1", "192.0.2.2", "2001:db8::1", "2001:db8::2")
			ipv6First := gather("2001:db8::1", "2001:db8::2", "192.0.2.1", "192.0.2.2")
			interleaved := gather("2001:db8::1", "192.0.2.1", "2001:db8::2", "192.0.2.2")
			require.Equal(t, ipv4First, ipv6First)
			require.Equal(t, ipv4First, interleaved)

			require.Equal(t, ipv4First["192.0.2.1"], gather("192.0.2.1")["192.0.2.1"])
			require.Equal(t, ipv4First["2001:db8::1"], gather("2001:db8::1")["2001:db8::1"])

			unique := make(map[uint32]struct{})
			for _, priority := range ipv4First {
				unique[priority] = struct{}{}
			}
			require.Len(t, unique, len(ipv4First))

			require.Greater(t, ipv4First["2001:db8::1"], ipv4First["192.0.2.1"])
		})
	}
}

func TestRelayLocalCandidatePrioritiesKeepProtocolPref(t *testing.T) {
	agent := &Agent{localCandidates: make(map[NetworkType][]Candidate), log: logging.NewDefaultLoggerFactory().NewLogger("ice")}

	priorities := make(map[uint32]struct{})
	lowestOfPreviousProtocol := uint32(math.MaxUint32)
	for _, protocol := range []string{udp, relayProtocolDTLS, tcp, relayProtocolTLS} {
		lowest := uint32(math.MaxUint32)
		for i := range maxRelayLocalPreferenceStep + 2 {
			candidate, err := NewCandidateRelay(&CandidateRelayConfig{
				Network:       udp,
				Address:       "192.0.2." + strconv.Itoa(i+1),
				Port:          10000,
				Component:     ComponentRTP,
				RelayProtocol: protocol,
			})
			require.NoError(t, err)

			agent.setUniqueCandidatePriority(candidate)
			agent.localCandidates[candidate.NetworkType()] = append(agent.localCandidates[candidate.NetworkType()], candidate)

			require.Equal(
				t, relayProtocolPreference(protocol), candidate.LocalPreference()>>13,
				"protocol pref of %s candidate %d", protocol, i,
			)
			require.Less(t, candidate.Priority(), lowestOfPreviousProtocol, "%s candidate %d", protocol, i)
			if i <= maxRelayLocalPreferenceStep {
				require.NotContains(t, priorities, candidate.Priority())
				priorities[candidate.Priority()] = struct{}{}
			}
			lowest = min(lowest, candidate.Priority())
		}
		lowestOfPreviousProtocol = lowest
	}
}

func TestLiteLocalCandidatePriorityKeepsOverride(t *testing.T) {
	agent := &Agent{lite: true, localCandidates: make(map[NetworkType][]Candidate)}

	for i := range 2 {
		candidate, err := NewCandidateHost(&CandidateHostConfig{
			Network:   "udp",
			Address:   "192.0.2." + strconv.Itoa(i+1),
			Port:      10000,
			Component: ComponentRTP,
			Priority:  200,
		})
		require.NoError(t, err)

		agent.setUniqueCandidatePriority(candidate)
		agent.localCandidates[candidate.NetworkType()] = append(agent.localCandidates[candidate.NetworkType()], candidate)
		require.Equal(t, uint32(200), candidate.Priority())
	}
}

func TestCloseInConnectionStateCallback(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 5).Stop()

	disconnectedDuration := time.Second
	failedDuration := time.Second
	KeepaliveInterval := time.Duration(0)
	CheckInterval := 500 * time.Millisecond
	cfgGatherOptions := []GatherOption{WithURLs([]*stun.URI{}), WithNetworkTypes(supportedNetworkTypes())}
	cfg := []AgentOption{WithDisconnectedTimeout(disconnectedDuration), WithFailedTimeout(failedDuration), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(CheckInterval)}

	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	var aAgentClosed bool
	defer func() {
		if aAgentClosed {
			return
		}
		require.NoError(t, aAgent.Close())
	}()

	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()

	isClosed := make(chan any)
	isConnected := make(chan any)
	err = aAgent.OnConnectionStateChange(func(c ConnectionState) {
		switch c {
		case ConnectionStateConnected:
			<-isConnected
			require.NoError(t, aAgent.Close())
			aAgentClosed = true
		case ConnectionStateClosed:
			close(isClosed)
		default:
		}
	})
	require.NoError(t, err)

	connect(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)
	close(isConnected)

	<-isClosed
}

func TestRunTaskInConnectionStateCallback(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 5).Stop()

	oneSecond := time.Second
	KeepaliveInterval := time.Duration(0)
	CheckInterval := 50 * time.Millisecond
	cfgGatherOptions := []GatherOption{WithURLs([]*stun.URI{}), WithNetworkTypes(supportedNetworkTypes())}
	cfg := []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(CheckInterval)}

	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, aAgent.Close())
	}()
	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()

	isComplete := make(chan any)
	err = aAgent.OnConnectionStateChange(func(c ConnectionState) {
		if c == ConnectionStateConnected {
			_, _, errCred := aAgent.GetLocalUserCredentials()
			require.NoError(t, errCred)
			require.NoError(t, aAgent.Gather(WithLocalCredentials("", "")))
			close(isComplete)
		}
	})
	require.NoError(t, err)

	connect(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)

	<-isComplete
}

func TestRunTaskInSelectedCandidatePairChangeCallback(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 5).Stop()

	oneSecond := time.Second
	KeepaliveInterval := time.Duration(0)
	CheckInterval := 50 * time.Millisecond
	cfgGatherOptions := []GatherOption{WithURLs([]*stun.URI{}), WithNetworkTypes(supportedNetworkTypes())}
	cfg := []AgentOption{WithDisconnectedTimeout(oneSecond), WithFailedTimeout(oneSecond), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(CheckInterval)}

	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, aAgent.Close())
	}()
	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()

	isComplete := make(chan any)
	isTested := make(chan any)
	err = aAgent.OnSelectedCandidatePairChange(func(Candidate, Candidate) {
		go func() {
			_, _, errCred := aAgent.GetLocalUserCredentials()
			require.NoError(t, errCred)
			close(isTested)
		}()
	})
	require.NoError(t, err)

	err = aAgent.OnConnectionStateChange(func(c ConnectionState) {
		if c == ConnectionStateConnected {
			close(isComplete)
		}
	})
	require.NoError(t, err)

	connect(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)

	<-isComplete
	<-isTested
}

// Assert that a Lite agent goes to disconnected and failed.
func TestLiteLifecycle(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	aNotifier, aConnected := onConnected()
	aAgentGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	aAgent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
	require.NoError(t, err)
	var aClosed bool
	defer func() {
		if aClosed {
			return
		}
		require.NoError(t, aAgent.Close())
	}()
	require.NoError(t, aAgent.OnConnectionStateChange(aNotifier))

	disconnectedDuration := time.Second
	failedDuration := time.Second
	KeepaliveInterval := time.Duration(0)
	CheckInterval := 500 * time.Millisecond
	bAgentGatherOptions := []GatherOption{
		WithCandidateTypes([]CandidateType{CandidateTypeHost}),
		WithNetworkTypes(supportedNetworkTypes()),
	}
	bAgent, err := NewAgent(
		WithICELite(true),
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithDisconnectedTimeout(disconnectedDuration),
		WithFailedTimeout(failedDuration),
		WithKeepaliveInterval(KeepaliveInterval),
		WithCheckInterval(CheckInterval),
	)
	require.NoError(t, err)
	var bClosed bool
	defer func() {
		if bClosed {
			return
		}
		require.NoError(t, bAgent.Close())
	}()

	bConnected := make(chan any)
	bDisconnected := make(chan any)
	bFailed := make(chan any)

	require.NoError(t, bAgent.OnConnectionStateChange(func(c ConnectionState) {
		switch c {
		case ConnectionStateConnected:
			close(bConnected)
		case ConnectionStateDisconnected:
			close(bDisconnected)
		case ConnectionStateFailed:
			close(bFailed)
		default:
		}
	}))

	connectWithVNet(t, bAgent, aAgent, bAgentGatherOptions, aAgentGatherOptions)

	<-aConnected
	<-bConnected
	require.NoError(t, aAgent.Close())
	aClosed = true

	<-bDisconnected
	<-bFailed
	require.NoError(t, bAgent.Close())
	bClosed = true
}

func TestValidateSelectedPairTransitions(t *testing.T) {
	agent := &Agent{
		disconnectedTimeout: time.Second,
		failedTimeout:       time.Second,
		connectionState:     ConnectionStateConnected,
		connectionStateNotifier: &handlerNotifier[ConnectionState]{
			handler: func(ConnectionState) {},
			done:    make(chan struct{}),
		},
		log: logging.NewDefaultLoggerFactory().NewLogger("test"),
	}

	local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "1.1.1.1", Port: 1000, Component: ComponentRTP})
	require.NoError(t, err)

	remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "2.2.2.2", Port: 2000, Component: ComponentRTP})
	require.NoError(t, err)

	remote.setLastReceived(time.Now().Add(-3 * time.Second))

	pair := newCandidatePair(local, remote, true)
	pair.consentStartedAt = time.Now()
	agent.selectedPair.Store(pair)

	require.True(t, agent.validateSelectedPair())
	require.Equal(t, ConnectionStateDisconnected, agent.connectionState)

	require.True(t, agent.validateSelectedPair())
	require.Equal(t, ConnectionStateFailed, agent.connectionState)
}

func TestNilCandidate(t *testing.T) {
	a, err := NewAgent()
	require.NoError(t, err)

	require.NoError(t, a.AddRemoteCandidate(nil))
	require.NoError(t, a.Close())
}

func TestNilCandidatePair(t *testing.T) {
	a, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, a.Close())
	}()

	a.setSelectedPair(nil)
}

func TestGetSelectedCandidatePair(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: logging.NewDefaultLoggerFactory()})
	require.NoError(t, err)

	net, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.1"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net))

	require.NoError(t, wan.Start())
	cfgGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	cfg := []AgentOption{WithNet(net)}

	aAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, aAgent.Close())
	}()

	bAgent, err := NewAgent(cfg...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, bAgent.Close())
	}()

	aAgentPair, err := aAgent.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.Nil(t, aAgentPair)

	bAgentPair, err := bAgent.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.Nil(t, bAgentPair)

	connect(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)

	aAgentPair, err = aAgent.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.NotNil(t, aAgentPair)

	bAgentPair, err = bAgent.GetSelectedCandidatePair()
	require.NoError(t, err)
	require.NotNil(t, bAgentPair)

	require.True(t, bAgentPair.Local.Equal(aAgentPair.Remote))
	require.True(t, bAgentPair.Remote.Equal(aAgentPair.Local))

	aSelected := aAgent.getSelectedPair()
	require.Equal(t, aSelected.Local.ID(), aAgentPair.Local.ID())
	require.Equal(t, aSelected.Remote.ID(), aAgentPair.Remote.ID())

	require.NoError(t, wan.Stop())
}

func TestAcceptAggressiveNomination(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	// Create a network with two interfaces
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: logging.NewDefaultLoggerFactory()})
	require.NoError(t, err)

	net0, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.1"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net0))

	net1, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.2", "192.168.0.3", "192.168.0.4"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net1))

	require.NoError(t, wan.Start())

	testCases := []struct {
		name                            string
		isLite                          bool
		enableUseCandidateCheckPriority bool
		useHigherPriority               bool
		isExpectedToSwitch              bool
	}{
		{"should accept higher priority - full agent", false, false, true, true},
		{"should not accept lower priority - full agent", false, false, false, false},
		{"should accept higher priority - no use-candidate priority check - lite agent", true, false, true, true},
		{"should accept lower priority - no use-candidate priority check - lite agent", true, false, false, true},
		{"should accept higher priority - use-candidate priority check - lite agent", true, true, true, true},
		{"should not accept lower priority - use-candidate priority check - lite agent", true, true, false, false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			aNotifier, aConnected := onConnected()
			bNotifier, bConnected := onConnected()

			KeepaliveInterval := time.Hour
			cfg0GatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4, NetworkTypeUDP6})}
			cfg0 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net0), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(KeepaliveInterval), WithICELite(tc.isLite)}
			if tc.enableUseCandidateCheckPriority {
				cfg0 = append(cfg0, WithEnableUseCandidateCheckPriority())
			}
			if tc.isLite {
				cfg0GatherOptions = append(cfg0GatherOptions, WithCandidateTypes([]CandidateType{CandidateTypeHost}))
			}

			var aAgent, bAgent *Agent
			aAgent, err = NewAgent(cfg0...)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, aAgent.Close())
			}()
			require.NoError(t, aAgent.OnConnectionStateChange(aNotifier))
			cfg1GatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4, NetworkTypeUDP6})}
			cfg1 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net1), WithKeepaliveInterval(KeepaliveInterval), WithCheckInterval(KeepaliveInterval)}

			bAgent, err = NewAgent(cfg1...)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, bAgent.Close())
			}()
			require.NoError(t, bAgent.OnConnectionStateChange(bNotifier))

			connect(t, aAgent, bAgent, cfg0GatherOptions, cfg1GatherOptions)

			// Ensure pair selected
			// Note: this assumes ConnectionStateConnected is thrown after selecting the final pair
			<-aConnected
			<-bConnected

			// Send new USE-CANDIDATE message with priority to update the selected pair
			buildMsg := func(class stun.MessageClass, username, key string, priority uint32) *stun.Message {
				msg, err1 := stun.Build(stun.NewType(stun.MethodBinding, class), stun.TransactionID, stun.NewUsername(username), UseCandidate(), PriorityAttr(priority), stun.NewShortTermIntegrity(key), stun.Fingerprint)
				require.NoError(t, err1)

				return msg
			}

			selectedCh := make(chan Candidate, 1)
			var expectNewSelectedCandidate Candidate
			err = aAgent.OnSelectedCandidatePairChange(func(_, remote Candidate) {
				selectedCh <- remote
			})
			require.NoError(t, err)
			var bcandidates []Candidate
			bcandidates, err = bAgent.GetLocalCandidates()
			require.NoError(t, err)
			selectedPriority := aAgent.getSelectedPair().Remote.Priority()

			for _, cand := range bcandidates {
				if cand != bAgent.getSelectedPair().Local { //nolint:nestif
					if expectNewSelectedCandidate == nil {
					expected_change_priority:
						for _, candidates := range aAgent.remoteCandidates {
							for _, candidate := range candidates {
								if candidate.Equal(cand) {
									if tc.useHigherPriority {
										candidate.(*CandidateHost).priorityOverride = selectedPriority + 1000 //nolint:forcetypeassert
									} else {
										candidate.(*CandidateHost).priorityOverride = selectedPriority - 1000 //nolint:forcetypeassert
									}

									break expected_change_priority
								}
							}
						}
						if tc.isExpectedToSwitch {
							expectNewSelectedCandidate = cand
						} else {
							expectNewSelectedCandidate = aAgent.getSelectedPair().Remote
						}
					} else {
						// a smaller change for other candidates other the new expected one
					change_priority:
						for _, candidates := range aAgent.remoteCandidates {
							for _, candidate := range candidates {
								if candidate.Equal(cand) {
									if tc.useHigherPriority {
										candidate.(*CandidateHost).priorityOverride = selectedPriority + 500 //nolint:forcetypeassert
									} else {
										candidate.(*CandidateHost).priorityOverride = selectedPriority - 500 //nolint:forcetypeassert
									}

									break change_priority
								}
							}
						}
					}
					_, err = cand.writeTo(buildMsg(stun.ClassRequest, aAgent.localUfrag+":"+aAgent.remoteUfrag, aAgent.localPwd, cand.Priority()).Raw, bAgent.getSelectedPair().Remote)
					require.NoError(t, err)
				}
			}

			// Wait until either we observe the expected switch or the timeout elapses,
			// Ugly but makes the tests less flaky, especially on Windows.
			timeout := 3 * time.Second

			deadline := time.Now().Add(timeout)
			observedExpected := false
		waitLoop:
			for time.Now().Before(deadline) {
				select {
				case selected := <-selectedCh:
					if tc.isExpectedToSwitch {
						if selected.Equal(expectNewSelectedCandidate) {
							observedExpected = true

							break waitLoop
						}
					}
				default:
					time.Sleep(10 * time.Millisecond)
				}
			}

			if tc.isExpectedToSwitch {
				if !observedExpected {
					// Verify the agent's final selected pair if we didn't observe the event directly.
					require.True(t, aAgent.getSelectedPair().Remote.Equal(expectNewSelectedCandidate))
				}
			} else {
				// Ensure no switch happened by checking the agent's final selected pair.
				require.True(t, aAgent.getSelectedPair().Remote.Equal(expectNewSelectedCandidate))
			}
		})
	}

	require.NoError(t, wan.Stop())
}

// Close can deadlock but GracefulClose must not.
func TestAgentGracefulCloseDeadlock(t *testing.T) {
	defer test.CheckRoutinesStrict(t)()
	defer test.TimeOut(time.Second * 5).Stop()
	configGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	config := []AgentOption{}
	aAgent, err := NewAgent(config...)
	require.NoError(t, err)
	var aAgentClosed bool
	defer func() {
		if aAgentClosed {
			return
		}
		require.NoError(t, aAgent.Close())
	}()

	bAgent, err := NewAgent(config...)
	require.NoError(t, err)
	var bAgentClosed bool
	defer func() {
		if bAgentClosed {
			return
		}
		require.NoError(t, bAgent.Close())
	}()

	var connected, closeNow, closed sync.WaitGroup
	connected.Add(2)
	closeNow.Add(1)
	closed.Add(2)
	closeHdlr := func(agent *Agent, agentClosed *bool) {
		require.NoError(t, agent.OnConnectionStateChange(func(cs ConnectionState) {
			if cs == ConnectionStateConnected {
				connected.Done()
				closeNow.Wait()

				go func() {
					require.NoError(t, agent.GracefulClose())
					*agentClosed = true
					closed.Done()
				}()
			}
		}))
	}

	closeHdlr(aAgent, &aAgentClosed)
	closeHdlr(bAgent, &bAgentClosed)

	t.Log("connecting agents")
	_, _ = connect(t, aAgent, bAgent, configGatherOptions, configGatherOptions)

	t.Log("waiting for them to confirm connection in callback")
	connected.Wait()

	t.Log("tell them to close themselves in the same callback and wait")
	closeNow.Done()
	closed.Wait()
}

func TestSetCandidatesUfrag(t *testing.T) {
	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	dummyConn := &net.UDPConn{}

	for i := range 5 {
		cfg := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 1000 + i, Component: 1}

		cand, errCand := NewCandidateHost(&cfg)
		require.NoError(t, errCand)

		err = agent.addCandidate(context.Background(), cand, dummyConn, nil, false)
		require.NoError(t, err)
	}

	actualCandidates, err := agent.GetLocalCandidates()
	require.NoError(t, err)

	for _, candidate := range actualCandidates {
		ext, ok := candidate.GetExtension("ufrag")

		require.True(t, ok)
		require.Equal(t, agent.localUfrag, ext.Value)
	}
}

func TestAddingCandidatesFromOtherGenerations(t *testing.T) {
	agent, err := NewAgent()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	agent.gatherGeneration = 3

	dummyConn := &net.UDPConn{}

	for i := range 5 {
		cfg := CandidateHostConfig{Network: "udp", Address: "192.168.0.2", Port: 1000 + i, Component: 1}

		cand, errCand := NewCandidateHost(&cfg)
		require.NoError(t, errCand)

		generation := uint64(i) //nolint:gosec
		err = agent.addCandidate(context.Background(), cand, dummyConn, &generation, false)
		require.NoError(t, err)
	}

	actualCandidates, err := agent.GetLocalCandidates()
	require.NoError(t, err)
	require.Equal(t, 1, len(actualCandidates), "Only the candidate with a matching generation should be added")

	ext, ok := actualCandidates[0].GetExtension("generation")
	require.True(t, ok)

	generation, err := strconv.ParseUint(ext.Value, 10, 64)
	require.NoError(t, err)
	require.Equal(t, agent.gatherGeneration, generation)
}

func TestAlwaysSentKeepAlive(t *testing.T) {
	for _, interval := range []time.Duration{0, time.Millisecond} {
		t.Run(interval.String(), func(t *testing.T) {
			agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithKeepaliveInterval(interval))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, agent.Close()) })
			local := newHostLocal(t)
			packets := &mockPacketConnWithCapture{}
			local.conn = packets
			pair := agent.addPair(local, newHostRemote(t))
			pair.state = CandidatePairStateSucceeded
			pair.UpdateRoundTripTime(time.Millisecond)
			agent.setSelectedPair(pair)

			for sent := 1; sent <= 2; sent++ {
				agent.checkKeepalive()
				require.Len(t, packets.sentPackets, sent)
			}
		})
	}
}

func TestRoleConflict(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(time.Second * 30).Stop()

	runTest := func(t *testing.T, doDial bool) {
		t.Helper()
		cfgGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
		cfg := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithInterfaceFilter(problematicNetworkInterfaces)}

		aAgent, err := NewAgent(cfg...)
		require.NoError(t, err)

		bAgent, err := NewAgent(cfg...)
		require.NoError(t, err)

		isConnected := make(chan any)
		err = aAgent.OnConnectionStateChange(func(c ConnectionState) {
			if c == ConnectionStateConnected {
				close(isConnected)
			}
		})
		require.NoError(t, err)

		gatherAndExchangeCandidates(t, aAgent, bAgent, cfgGatherOptions, cfgGatherOptions)

		go func() {
			ufrag, pwd, routineErr := bAgent.GetLocalUserCredentials()
			require.NoError(t, routineErr)

			if doDial {
				_, routineErr = aAgent.Dial(context.TODO(), ufrag, pwd)
			} else {
				_, routineErr = aAgent.Accept(context.TODO(), ufrag, pwd)
			}
			require.NoError(t, routineErr)
		}()

		ufrag, pwd, err := aAgent.GetLocalUserCredentials()
		require.NoError(t, err)

		if doDial {
			_, err = bAgent.Dial(context.TODO(), ufrag, pwd)
		} else {
			_, err = bAgent.Accept(context.TODO(), ufrag, pwd)
		}
		require.NoError(t, err)

		<-isConnected

		require.NoError(t, aAgent.Close())
		require.NoError(t, bAgent.Close())
	}

	t.Run("Controlling", func(t *testing.T) {
		runTest(t, true)
	})

	t.Run("Controlled", func(t *testing.T) {
		runTest(t, false)
	})
}

func TestRoleConflictErrorResponse(t *testing.T) { //nolint:cyclop
	defer test.CheckRoutines(t)()
	defer test.TimeOut(30 * time.Second).Stop()

	for _, testCase := range []struct {
		name          string
		isControlling bool
		aTieBreaker   uint64
		bTieBreaker   uint64
	}{
		{name: "Controlled", isControlling: false, aTieBreaker: 2, bTieBreaker: 1},
		{name: "Controlling", isControlling: true, aTieBreaker: 1, bTieBreaker: 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			const (
				aIP = "192.168.0.1"
				bIP = "192.168.0.2"
			)

			wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: logging.NewDefaultLoggerFactory()})
			require.NoError(t, err)
			defer func() { require.NoError(t, wan.Stop()) }()

			var allowBRequests, sawRoleConflict atomic.Bool
			wan.AddChunkFilter(func(chunk vnet.Chunk) bool {
				source, ok := chunk.SourceAddr().(*net.UDPAddr)
				if !ok || !source.IP.Equal(net.ParseIP(bIP)) || !stun.IsMessage(chunk.UserData()) {
					return true
				}

				msg := &stun.Message{Raw: chunk.UserData()}
				if decodeErr := msg.Decode(); decodeErr != nil {
					return true
				}

				if msg.Type.Class == stun.ClassRequest {
					// Do not let B resolve A's conflict through the existing
					// inbound-request path before A processes the 487.
					return allowBRequests.Load()
				}
				if msg.Type.Class == stun.ClassErrorResponse {
					var errorCode stun.ErrorCodeAttribute
					if errorCode.GetFrom(msg) == nil && errorCode.Code == stun.CodeRoleConflict {
						sawRoleConflict.Store(true)
					}
				}

				return true
			})

			netA, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{aIP}})
			require.NoError(t, err)
			require.NoError(t, wan.AddNet(netA))
			netB, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{bIP}})
			require.NoError(t, err)
			require.NoError(t, wan.AddNet(netB))
			require.NoError(t, wan.Start())

			checkInterval := 20 * time.Millisecond
			newAgent := func(network *vnet.Net) *Agent {
				agent, newErr := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithCheckInterval(checkInterval), WithNet(network))
				require.NoError(t, newErr)

				return agent
			}

			aAgent := newAgent(netA)
			defer func() { require.NoError(t, aAgent.Close()) }()
			bAgent := newAgent(netB)
			defer func() { require.NoError(t, bAgent.Close()) }()

			gatherAndExchangeCandidates(t, aAgent, bAgent)
			aUfrag, aPwd, err := aAgent.GetLocalUserCredentials()
			require.NoError(t, err)
			bUfrag, bPwd, err := bAgent.GetLocalUserCredentials()
			require.NoError(t, err)

			require.NoError(t, aAgent.loop.Run(context.Background(), func(context.Context) {
				aAgent.tieBreaker = testCase.aTieBreaker
			}))
			require.NoError(t, bAgent.loop.Run(context.Background(), func(context.Context) {
				bAgent.tieBreaker = testCase.bTieBreaker
			}))

			aConnected := make(chan struct{})
			bConnected := make(chan struct{})
			require.NoError(t, aAgent.OnConnectionStateChange(func(state ConnectionState) {
				if state == ConnectionStateConnected {
					close(aConnected)
				}
			}))
			require.NoError(t, bAgent.OnConnectionStateChange(func(state ConnectionState) {
				if state == ConnectionStateConnected {
					close(bConnected)
				}
			}))

			// Start B first so its role is established before A's request arrives.
			// B's requests remain blocked until A switches solely from the 487.
			require.NoError(t, bAgent.startConnectivityChecks(testCase.isControlling, aUfrag, aPwd))
			require.NoError(t, aAgent.startConnectivityChecks(testCase.isControlling, bUfrag, bPwd))

			require.Eventually(t, func() bool {
				return sawRoleConflict.Load() &&
					aAgent.isControlling.Load() == !testCase.isControlling
			}, 5*time.Second, 10*time.Millisecond)

			allowBRequests.Store(true)
			for _, connected := range []<-chan struct{}{aConnected, bConnected} {
				select {
				case <-connected:
				case <-time.After(5 * time.Second):
					require.FailNow(t, "both agents did not reach Connected")
				}
			}
		})
	}
}

func TestDefaultCandidateTypes(t *testing.T) {
	expected := []CandidateType{CandidateTypeHost, CandidateTypeServerReflexive, CandidateTypeRelay}

	first := defaultCandidateTypes()
	require.Equal(t, expected, first)

	first[0] = CandidateTypeRelay

	second := defaultCandidateTypes()
	require.Equal(t, expected, second)
}

func TestDefaultRelayAcceptanceMinWaitFor(t *testing.T) {
	t.Run("relay only defaults to zero wait", func(t *testing.T) {
		wait := defaultRelayAcceptanceMinWaitFor([]CandidateType{CandidateTypeRelay})
		require.Equal(t, defaultRelayOnlyAcceptanceMinWait, wait)
	})

	t.Run("empty candidate types uses general relay wait", func(t *testing.T) {
		wait := defaultRelayAcceptanceMinWaitFor(nil)
		require.Equal(t, defaultRelayAcceptanceMinWait, wait)
	})

	t.Run("mixed candidate types uses general relay wait", func(t *testing.T) {
		wait := defaultRelayAcceptanceMinWaitFor([]CandidateType{CandidateTypeHost, CandidateTypeRelay})
		require.Equal(t, defaultRelayAcceptanceMinWait, wait)
	})
}

func TestAgentOptionsUseProvidedValues(t *testing.T) {
	valMaxBindingReq := uint16(0)
	valSrflxWait := 111 * time.Millisecond
	valPrflxWait := 222 * time.Millisecond
	valRelayWait := 3 * time.Second
	valStunTimeout := 4 * time.Second

	cfg := []AgentOption{WithMaxBindingRequests(valMaxBindingReq), WithSrflxAcceptanceMinWait(valSrflxWait), WithPrflxAcceptanceMinWait(valPrflxWait), WithRelayAcceptanceMinWait(valRelayWait), WithSTUNGatherTimeout(valStunTimeout)}
	var a Agent
	for _, opt := range cfg {
		require.NoError(t, opt.applyAgent(&a))
	}

	require.Equal(t, valMaxBindingReq, a.maxBindingRequests, "expected override for MaxBindingRequests")
	require.Equal(t, valSrflxWait, a.srflxAcceptanceMinWait, "expected override for SrflxAcceptanceMinWait")
	require.Equal(t, valPrflxWait, a.prflxAcceptanceMinWait, "expected override for PrflxAcceptanceMinWait")
	require.Equal(t, valRelayWait, a.relayAcceptanceMinWait, "expected override for RelayAcceptanceMinWait")
	require.Equal(t, valStunTimeout, a.stunGatherTimeout, "expected override for STUNGatherTimeout")
}

// TestAutomaticRenominationWithVNet tests automatic renomination with simple vnet setup.
// This is a simplified test that verifies the renomination mechanism triggers correctly.
func TestAutomaticRenominationWithVNet(t *testing.T) {
	defer test.CheckRoutines(t)()

	loggerFactory := logging.NewDefaultLoggerFactory()

	// Create simple vnet with two agents on same network (no NAT)
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: loggerFactory})
	require.NoError(t, err)

	net0, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.1"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net0))

	net1, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.2"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net1))

	require.NoError(t, wan.Start())
	defer wan.Stop() //nolint:errcheck

	// Create agents with automatic renomination
	keepaliveInterval := 100 * time.Millisecond
	checkInterval := 50 * time.Millisecond
	renominationInterval := 200 * time.Millisecond
	agent1GatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
	agent1, err := NewAgent(
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithNet(net0),
		WithKeepaliveInterval(keepaliveInterval),
		WithCheckInterval(checkInterval),
		WithRenomination(DefaultNominationValueGenerator()),
		WithAutomaticRenomination(renominationInterval),
	)
	require.NoError(t, err)
	defer agent1.Close() //nolint:errcheck
	agent2GatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
	agent2, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net1), WithKeepaliveInterval(keepaliveInterval), WithCheckInterval(checkInterval))
	require.NoError(t, err)
	defer agent2.Close() //nolint:errcheck

	agent2.enableRenomination = true
	agent2.nominationValueGenerator = DefaultNominationValueGenerator()

	// Connect the agents using the existing helper
	conn1, conn2 := connectWithVNet(t, agent1, agent2, agent1GatherOptions, agent2GatherOptions)

	// Verify connection works
	testData := []byte("test data")
	_, err = conn1.Write(testData)
	require.NoError(t, err)

	buf := make([]byte, len(testData))
	_, err = conn2.Read(buf)
	require.NoError(t, err)
	require.Equal(t, testData, buf)
}

func TestAutomaticRenominationGivesUpOnSilentCandidate(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(30 * time.Second).Stop()

	loggerFactory := logging.NewDefaultLoggerFactory()

	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: loggerFactory})
	require.NoError(t, err)

	net0, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.1"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net0))

	net1, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.2"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net1))

	require.NoError(t, wan.Start())
	defer wan.Stop() //nolint:errcheck

	const maxBindingRequests = uint16(5)
	keepaliveInterval := 15 * time.Millisecond
	checkInterval := 15 * time.Millisecond
	renominationInterval := 50 * time.Millisecond

	gatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
	agent1, err := NewAgent(
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithNet(net0),
		WithKeepaliveInterval(keepaliveInterval),
		WithCheckInterval(checkInterval),
		WithMaxBindingRequests(maxBindingRequests),
		WithRenomination(DefaultNominationValueGenerator()),
		WithAutomaticRenomination(renominationInterval),
	)
	require.NoError(t, err)
	defer agent1.Close() //nolint:errcheck

	agent2, err := NewAgent(
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithNet(net1),
		WithKeepaliveInterval(keepaliveInterval),
		WithCheckInterval(checkInterval),
		WithRenomination(DefaultNominationValueGenerator()),
	)
	require.NoError(t, err)
	defer agent2.Close() //nolint:errcheck

	// Pass agent2 first (Accept/controlled) and agent1 second (Dial/controlling)
	// so agent1 runs the controlling selector's automatic renomination keepalive loop.
	conn2, conn1 := connectWithVNet(t, agent2, agent1, gatherOptions, gatherOptions)
	defer conn1.Close() //nolint:errcheck
	defer conn2.Close() //nolint:errcheck

	// Add a remote candidate that will never answer STUN connectivity checks.
	silentRemote, err := UnmarshalCandidate("999999999 1 udp 2130706431 192.168.0.99 9999 typ host")
	require.NoError(t, err)
	require.NoError(t, agent1.AddRemoteCandidate(silentRemote))

	// Wait through many keepalive intervals (~30 intervals).
	time.Sleep(450 * time.Millisecond)

	var (
		foundSilent   bool
		silentStat    CandidatePairStats
		foundSelected bool
		selectedStat  CandidatePairStats
	)
	for _, stat := range agent1.GetCandidatePairsStats() {
		switch {
		case stat.RemoteCandidateID == silentRemote.ID():
			foundSilent = true
			silentStat = stat
		case stat.Nominated:
			foundSelected = true
			selectedStat = stat
		}
	}

	require.True(t, foundSilent, "expected candidate pair for silent remote candidate")
	require.True(t, foundSelected, "expected nominated candidate pair")
	assert.Equal(t, CandidatePairStateFailed, silentStat.State)
	assert.Greater(t, silentStat.RequestsSent, uint64(0))
	assert.LessOrEqual(t, silentStat.RequestsSent, uint64(maxBindingRequests+2))
	assert.Equal(t, CandidatePairStateSucceeded, selectedStat.State)
	assert.Greater(t, selectedStat.RequestsSent, uint64(maxBindingRequests+2))
}

// TestAutomaticRenominationRTTImprovement tests that automatic renomination
// triggers when RTT significantly improves.
func TestAutomaticRenominationRTTImprovement(t *testing.T) {
	defer test.CheckRoutines(t)()

	// This test verifies the RTT-based renomination logic
	agent, err := NewAgent()
	require.NoError(t, err)
	defer agent.Close() //nolint:errcheck

	// Create two pairs with different RTTs
	localHost1, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.1.1", Port: 10000, Component: 1})
	require.NoError(t, err)

	localHost2, err := NewCandidateHost(&CandidateHostConfig{
		Network:   "udp",
		Address:   "192.168.1.3", // Different address
		Port:      10001,
		Component: 1,
	})
	require.NoError(t, err)

	remoteHost, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.1.2", Port: 20000, Component: 1})
	require.NoError(t, err)

	// Current pair with high RTT
	currentPair := newCandidatePair(localHost1, remoteHost, true)
	currentPair.state = CandidatePairStateSucceeded
	currentPair.UpdateRoundTripTime(100 * time.Millisecond)

	// Candidate pair with significantly better RTT (>10ms improvement)
	betterPair := newCandidatePair(localHost2, remoteHost, true)
	betterPair.state = CandidatePairStateSucceeded
	betterPair.UpdateRoundTripTime(50 * time.Millisecond) // 50ms improvement

	// Should trigger renomination due to RTT improvement
	shouldRenominate := agent.shouldRenominate(currentPair, betterPair)
	require.True(t, shouldRenominate, "Should renominate for >10ms RTT improvement")

	// Test with small RTT improvement (<10ms)
	slightlyBetterPair := newCandidatePair(localHost2, remoteHost, true)
	slightlyBetterPair.state = CandidatePairStateSucceeded
	slightlyBetterPair.UpdateRoundTripTime(95 * time.Millisecond) // Only 5ms improvement

	shouldRenominate = agent.shouldRenominate(currentPair, slightlyBetterPair)
	require.False(t, shouldRenominate, "Should not renominate for <10ms RTT improvement")
}

// TestAutomaticRenominationRelayToDirect tests that automatic renomination
// always prefers direct connections over relay connections.
func TestAutomaticRenominationRelayToDirect(t *testing.T) {
	defer test.CheckRoutines(t)()

	agent, err := NewAgent()
	require.NoError(t, err)
	defer agent.Close() //nolint:errcheck

	// Create relay pair
	localRelay, err := NewCandidateRelay(&CandidateRelayConfig{Network: "udp", Address: "10.0.0.1", Port: 30000, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "192.168.1.1"}, {Key: "rport", Value: "10000"}}})
	require.NoError(t, err)

	remoteRelay, err := NewCandidateRelay(&CandidateRelayConfig{Network: "udp", Address: "10.0.0.2", Port: 40000, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "192.168.1.2"}, {Key: "rport", Value: "20000"}}})
	require.NoError(t, err)

	relayPair := newCandidatePair(localRelay, remoteRelay, true)
	relayPair.state = CandidatePairStateSucceeded
	relayPair.UpdateRoundTripTime(50 * time.Millisecond)

	// Create host pair with similar RTT
	localHost, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.1.1", Port: 10000, Component: 1})
	require.NoError(t, err)

	remoteHost, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "192.168.1.2", Port: 20000, Component: 1})
	require.NoError(t, err)

	hostPair := newCandidatePair(localHost, remoteHost, true)
	hostPair.state = CandidatePairStateSucceeded
	hostPair.UpdateRoundTripTime(45 * time.Millisecond) // Similar RTT

	// Should always prefer direct over relay
	shouldRenominate := agent.shouldRenominate(relayPair, hostPair)
	require.True(t, shouldRenominate, "Should always renominate from relay to direct connection")
}

func TestRemoteDialIPForLocalInterface(t *testing.T) {
	t.Run("adds local zone for zone-less link-local IPv6", func(t *testing.T) {
		remote := netip.MustParseAddr("fe80::1234")
		local := netip.MustParseAddr("fe80::1%eth0")

		got := remoteDialIPForLocalInterface(remote, local)
		require.Equal(t, netip.MustParseAddr("fe80::1234%eth0"), got)
	})

	t.Run("keeps existing remote zone", func(t *testing.T) {
		remote := netip.MustParseAddr("fe80::1234%eth9")
		local := netip.MustParseAddr("fe80::1%eth0")

		got := remoteDialIPForLocalInterface(remote, local)
		require.Equal(t, remote, got)
	})

	t.Run("does not modify global IPv6", func(t *testing.T) {
		remote := netip.MustParseAddr("2001:db8::1234")
		local := netip.MustParseAddr("fe80::1%eth0")

		got := remoteDialIPForLocalInterface(remote, local)
		require.Equal(t, remote, got)
	})

	t.Run("does not modify zone-less link-local when local has no zone", func(t *testing.T) {
		remote := netip.MustParseAddr("fe80::1234")
		local := netip.MustParseAddr("2001:db8::1")

		got := remoteDialIPForLocalInterface(remote, local)
		require.Equal(t, remote, got)
	})
}

func TestMDNSQueryTimeout(t *testing.T) {
	t.Run("falls back to default when unset", func(t *testing.T) {
		agent := &Agent{}
		require.Equal(t, defaultSTUNGatherTimeout, agent.mDNSQueryTimeout())
	})

	t.Run("uses configured stun gather timeout when set", func(t *testing.T) {
		agent := &Agent{stunGatherTimeout: 3 * time.Second}
		require.Equal(t, 3*time.Second, agent.mDNSQueryTimeout())
	})
}

func TestAddRemoteCandidateIndependentFromTURNTransportSelection(t *testing.T) {
	t.Run("accepts UDP relay candidate with tcp-only configured network types and TURN/TCP URL", func(t *testing.T) {
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeTCP4}), WithCandidateTypes([]CandidateType{CandidateTypeRelay}), WithURLs([]*stun.URI{{Scheme: stun.SchemeTypeTURN, Proto: stun.ProtoTypeTCP, Host: "turn.example.com", Port: 3478, Username: "user", Password: "pass"}})}
		agent, err := NewAgent()
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		cand, err := NewCandidateRelay(&CandidateRelayConfig{Network: udp, Address: "198.51.100.2", Port: 5000, Component: ComponentRTP, Extensions: []CandidateExtension{{Key: "raddr", Value: "192.0.2.10"}, {Key: "rport", Value: "4000"}}})
		require.NoError(t, err)

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			accepted := agent.addRemoteCandidate(cand) // nolint:contextcheck
			require.True(t, accepted)
			require.Len(t, agent.remoteCandidates[NetworkTypeUDP4], 1)
		}))
	})

	// nolint:dupl
	t.Run("accepts UDP host candidate with tcp-only configured network types and TURN/TCP URL", func(t *testing.T) {
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeTCP4}), WithCandidateTypes([]CandidateType{CandidateTypeRelay}), WithURLs([]*stun.URI{{Scheme: stun.SchemeTypeTURN, Proto: stun.ProtoTypeTCP, Host: "turn.example.com", Port: 3478, Username: "user", Password: "pass"}})}
		agent, err := NewAgent()
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		cand, err := UnmarshalCandidate("1052353102 1 udp 1675624447 198.51.100.20 5002 typ host")
		require.NoError(t, err)

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			accepted := agent.addRemoteCandidate(cand) // nolint:contextcheck
			require.True(t, accepted)
			require.Len(t, agent.remoteCandidates[NetworkTypeUDP4], 1)
		}))
	})

	// nolint:dupl
	t.Run("accepts UDP srflx candidate with tcp-only configured network types and TURN/TCP URL", func(t *testing.T) {
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeTCP4}), WithCandidateTypes([]CandidateType{CandidateTypeRelay}), WithURLs([]*stun.URI{{Scheme: stun.SchemeTypeTURN, Proto: stun.ProtoTypeTCP, Host: "turn.example.com", Port: 3478, Username: "user", Password: "pass"}})}
		agent, err := NewAgent()
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		cand, err := UnmarshalCandidate("1052353102 1 udp 1675624447 198.51.100.21 5003 typ srflx raddr 192.0.2.21 rport 4003")
		require.NoError(t, err)

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			accepted := agent.addRemoteCandidate(cand) // nolint:contextcheck
			require.True(t, accepted)
			require.Len(t, agent.remoteCandidates[NetworkTypeUDP4], 1)
		}))
	})

	t.Run("stores UDP relay candidate regardless of TURN URL transport", func(t *testing.T) {
		agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeTCP4}), WithCandidateTypes([]CandidateType{CandidateTypeRelay}), WithURLs([]*stun.URI{{Scheme: stun.SchemeTypeTURN, Proto: stun.ProtoTypeUDP, Host: "turn.example.com", Port: 3478}})}
		agent, err := NewAgent()
		require.NoError(t, err)
		gatherAndCollectCandidates(t, agent, agentGatherOptions...)
		defer func() {
			require.NoError(t, agent.Close())
		}()

		cand, err := NewCandidateRelay(&CandidateRelayConfig{Network: udp, Address: "198.51.100.3", Port: 5001, Component: ComponentRTP, Extensions: []CandidateExtension{{Key: "raddr", Value: "192.0.2.11"}, {Key: "rport", Value: "4001"}}})
		require.NoError(t, err)

		require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
			accepted := agent.addRemoteCandidate(cand) // nolint:contextcheck
			require.True(t, accepted)
			require.Len(t, agent.remoteCandidates[NetworkTypeUDP4], 1)
		}))
	})
}

type localAddrTCPMux struct {
	addr net.Addr
}

func (m *localAddrTCPMux) Close() error { return nil }

func (m *localAddrTCPMux) GetConnByUfrag(string, bool, net.IP) (net.PacketConn, error) {
	return nil, nil //nolint:nilnil
}

func (m *localAddrTCPMux) RemoveConnByUfrag(string) {}

func (m *localAddrTCPMux) LocalAddr() net.Addr { return m.addr }

func TestMDNSLocalAddressFromTCPMux(t *testing.T) {
	t.Run("nil for mixed network types", func(t *testing.T) {
		mux := &localAddrTCPMux{addr: &net.TCPAddr{IP: net.ParseIP("2001:db8::1")}}
		require.Nil(t, mDNSLocalAddressFromTCPMux(mux, []NetworkType{NetworkTypeTCP6, NetworkTypeUDP6}))
	})

	t.Run("nil for link-local IPv6 listener", func(t *testing.T) {
		mux := &localAddrTCPMux{addr: &net.TCPAddr{IP: net.ParseIP("fe80::1"), Zone: "eth0"}}
		require.Nil(t, mDNSLocalAddressFromTCPMux(mux, []NetworkType{NetworkTypeTCP6}))
	})

	t.Run("uses listener IP for TCP-only global IPv6", func(t *testing.T) {
		want := net.ParseIP("2001:db8::1")
		mux := &localAddrTCPMux{addr: &net.TCPAddr{IP: want, Zone: "wg0"}}

		got := mDNSLocalAddressFromTCPMux(mux, []NetworkType{NetworkTypeTCP6})
		require.Equal(t, want.To16(), got)
	})

	t.Run("nil for TCP mux without LocalAddr", func(t *testing.T) {
		require.Nil(t, mDNSLocalAddressFromTCPMux(&stubTCPMux{}, []NetworkType{NetworkTypeTCP4}))
	})
}

func TestAgentGetBestValidCandidatePair(t *testing.T) {
	fixture := setupTestAgentGetBestValidCandidatePair(t)
	defer func() {
		require.NoError(t, fixture.sut.Close())
	}()

	remoteCandidatesFromLowestPriorityToHighest := []Candidate{fixture.relayRemote, fixture.srflxRemote, fixture.prflxRemote, fixture.hostRemote}

	for _, remoteCandidate := range remoteCandidatesFromLowestPriorityToHighest {
		candidatePair := fixture.sut.addPair(fixture.hostLocal, remoteCandidate)
		candidatePair.state = CandidatePairStateSucceeded

		actualBestPair := fixture.sut.getBestValidCandidatePair()
		expectedBestPair := &CandidatePair{Remote: remoteCandidate, Local: fixture.hostLocal, state: CandidatePairStateSucceeded}

		require.Equal(t, actualBestPair.String(), expectedBestPair.String())
	}

	selected := fixture.sut.checklist[len(fixture.sut.checklist)-1]
	fixture.sut.setSelectedPair(selected)
	selected.lastResponseReceivedAt.Store(time.Now().Add(-31 * time.Second))
	require.Nil(t, fixture.sut.getBestValidCandidatePair(), "expiry of the selected pair tears down all candidates")
}

func setupTestAgentGetBestValidCandidatePair(t *testing.T) *TestAgentGetBestValidCandidatePairFixture {
	t.Helper()

	fixture := new(TestAgentGetBestValidCandidatePairFixture)
	fixture.hostLocal = newHostLocal(t)
	fixture.relayRemote = newRelayRemote(t)
	fixture.srflxRemote = newSrflxRemote(t)
	fixture.prflxRemote = newPrflxRemote(t)
	fixture.hostRemote = newHostRemote(t)

	agent, err := NewAgent()
	require.NoError(t, err)
	fixture.sut = agent

	return fixture
}

type TestAgentGetBestValidCandidatePairFixture struct {
	sut *Agent

	hostLocal   Candidate
	relayRemote Candidate
	srflxRemote Candidate
	prflxRemote Candidate
	hostRemote  Candidate
}

func TestNoBestAvailableCandidatePairAfterAgentConstruction(t *testing.T) {
	agent, err := NewAgent()
	require.NoError(t, err)

	defer func() {
		require.NoError(t, agent.Close())
	}()

	require.Nil(t, agent.getBestAvailableCandidatePair())
}

func TestOnSelectedCandidatePairChange(t *testing.T) {
	agent, candidatePair := fixtureTestOnSelectedCandidatePairChange(t)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	callbackCalled := make(chan struct{}, 1)
	err := agent.OnSelectedCandidatePairChange(func(_, _ Candidate) {
		close(callbackCalled)
	})
	require.NoError(t, err)

	err = agent.loop.Run(context.Background(), func(_ context.Context) {
		agent.setSelectedPair(candidatePair)
	})
	require.NoError(t, err)

	<-callbackCalled
}

func fixtureTestOnSelectedCandidatePairChange(t *testing.T) (*Agent, *CandidatePair) {
	t.Helper()

	agent, err := NewAgent()
	require.NoError(t, err)

	candidatePair := makeCandidatePair(t)

	return agent, candidatePair
}

func makeCandidatePair(t *testing.T) *CandidatePair {
	t.Helper()

	hostLocal := newHostLocal(t)
	relayRemote := newRelayRemote(t)

	candidatePair := newCandidatePair(hostLocal, relayRemote, false)

	return candidatePair
}

// newMuxForAddr creates a UDPMuxDefault with the correct socket family for the given address.
// This fixes Windows dual-stack issues where IPv6 sockets don't receive IPv4 traffic by default.
func newMuxForAddr(t *testing.T, addr *net.UDPAddr, loggerFactory logging.LoggerFactory) *UDPMuxDefault {
	t.Helper()
	var (
		network string
		laddr   *net.UDPAddr
	)

	switch {
	case addr.IP == nil || addr.IP.IsUnspecified():
		network = "udp4"
		laddr = &net.UDPAddr{IP: net.IPv4zero, Port: addr.Port}
	case addr.IP.To4() != nil:
		network = "udp4"
		laddr = &net.UDPAddr{IP: net.IPv4zero, Port: addr.Port}
	default:
		network = "udp6"
		laddr = &net.UDPAddr{IP: net.IPv6unspecified, Port: addr.Port}
	}

	pc, err := net.ListenUDP(network, laddr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pc.Close() })

	mux, err := NewUDPMuxDefault(UDPMuxParams{Logger: loggerFactory.NewLogger("ice"), UDPConn: pc})
	require.NoError(t, err)

	return mux
}

// TestMuxAgent is an end to end test over UDP mux, ensuring two agents could connect over mux.
func TestMuxAgent(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 30).Stop()

	const muxPort = 7686

	caseAddrs := map[string]*net.UDPAddr{
		"unspecified":  {Port: muxPort},
		"ipv4Loopback": {IP: net.IPv4(127, 0, 0, 1), Port: muxPort},
	}

	for subTest, addr := range caseAddrs {
		muxAddr := addr
		t.Run(subTest, func(t *testing.T) {
			loggerFactory := logging.NewDefaultLoggerFactory()
			udpMux := newMuxForAddr(t, muxAddr, loggerFactory)
			optsGatherOptions := []GatherOption{WithCandidateTypes([]CandidateType{CandidateTypeHost}), WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
			opts := []AgentOption{WithUDPMux(udpMux)}
			if addr.IP.IsLoopback() {
				opts = append(opts, WithIncludeLoopback())
			}
			muxedA, err := NewAgent(opts...)
			require.NoError(t, err)
			var muxedAClosed bool
			defer func() {
				if muxedAClosed {
					return
				}
				require.NoError(t, muxedA.Close())
			}()
			agentGatherOptions := []GatherOption{WithCandidateTypes([]CandidateType{CandidateTypeHost}), WithNetworkTypes(supportedNetworkTypes())}
			agent, err := NewAgent()
			require.NoError(t, err)
			var aClosed bool
			defer func() {
				if aClosed {
					return
				}
				require.NoError(t, agent.Close())
			}()

			conn, muxedConn := connect(t, agent, muxedA, agentGatherOptions, optsGatherOptions)

			pair := muxedA.getSelectedPair()
			require.NotNil(t, pair)
			require.Equal(t, muxPort, pair.Local.Port())

			// Send a packet to Mux
			data := []byte("hello world")
			_, err = conn.Write(data)
			require.NoError(t, err)

			buf := make([]byte, 1024)
			n, err := muxedConn.Read(buf)
			require.NoError(t, err)
			require.Equal(t, data, buf[:n])

			// Send a packet from Mux
			_, err = muxedConn.Write(data)
			require.NoError(t, err)

			n, err = conn.Read(buf)
			require.NoError(t, err)
			require.Equal(t, data, buf[:n])

			// Close it down
			require.NoError(t, conn.Close())
			aClosed = true
			require.NoError(t, muxedConn.Close())
			muxedAClosed = true
			require.NoError(t, udpMux.Close())

			// Expect error when reading from closed mux
			_, err = muxedConn.Read(data)
			require.Error(t, err)

			// Expect error when writing to closed mux
			_, err = muxedConn.Write(data)
			require.Error(t, err)
		})
	}
}

const (
	vnetGlobalIPA        = "27.1.1.1"
	vnetLocalIPA         = "192.168.0.1"
	vnetLocalSubnetMaskA = "24"
	vnetGlobalIPB        = "28.1.1.1"
	vnetLocalIPB         = "10.2.0.1"
	vnetLocalSubnetMaskB = "24"
	vnetSTUNServerIP     = "1.2.3.4"
	vnetSTUNServerPort   = 3478
)

type virtualNet struct {
	wan    *vnet.Router
	net0   *vnet.Net
	net1   *vnet.Net
	server *turn.Server
}

func (v *virtualNet) close() {
	v.server.Close() //nolint:errcheck,gosec
	v.wan.Stop()     //nolint:errcheck,gosec
}

func buildVNet(natType0, natType1 *vnet.NATType) (*virtualNet, error) { //nolint:cyclop
	loggerFactory := logging.NewDefaultLoggerFactory()

	// WAN
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: loggerFactory})
	if err != nil {
		return nil, err
	}

	wanNet, err := vnet.NewNet(&vnet.NetConfig{
		StaticIPs: []string{vnetSTUNServerIP}, // Will be assigned to eth0
	})
	if err != nil {
		return nil, err
	}

	err = wan.AddNet(wanNet)
	if err != nil {
		return nil, err
	}

	// LAN 0
	lan0, err := vnet.NewRouter(&vnet.RouterConfig{
		StaticIPs: func() []string {
			if natType0.Mode == vnet.NATModeNAT1To1 {
				return []string{vnetGlobalIPA + "/" + vnetLocalIPA}
			}

			return []string{vnetGlobalIPA}
		}(),
		CIDR:          vnetLocalIPA + "/" + vnetLocalSubnetMaskA,
		NATType:       natType0,
		LoggerFactory: loggerFactory,
	})
	if err != nil {
		return nil, err
	}

	net0, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{vnetLocalIPA}})
	if err != nil {
		return nil, err
	}

	err = lan0.AddNet(net0)
	if err != nil {
		return nil, err
	}

	err = wan.AddRouter(lan0)
	if err != nil {
		return nil, err
	}

	// LAN 1
	lan1, err := vnet.NewRouter(&vnet.RouterConfig{
		StaticIPs: func() []string {
			if natType1.Mode == vnet.NATModeNAT1To1 {
				return []string{vnetGlobalIPB + "/" + vnetLocalIPB}
			}

			return []string{vnetGlobalIPB}
		}(),
		CIDR:          vnetLocalIPB + "/" + vnetLocalSubnetMaskB,
		NATType:       natType1,
		LoggerFactory: loggerFactory,
	})
	if err != nil {
		return nil, err
	}

	net1, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{vnetLocalIPB}})
	if err != nil {
		return nil, err
	}

	err = lan1.AddNet(net1)
	if err != nil {
		return nil, err
	}

	err = wan.AddRouter(lan1)
	if err != nil {
		return nil, err
	}

	// Start routers
	err = wan.Start()
	if err != nil {
		return nil, err
	}

	server, err := addVNetSTUN(wanNet, loggerFactory)
	if err != nil {
		return nil, err
	}

	return &virtualNet{wan: wan, net0: net0, net1: net1, server: server}, nil
}

func addVNetSTUN(wanNet *vnet.Net, loggerFactory logging.LoggerFactory) (*turn.Server, error) {
	// Run TURN(STUN) server
	credMap := map[string]string{}
	credMap["user"] = "pass"
	wanNetPacketConn, err := wanNet.ListenPacket("udp", fmt.Sprintf("%s:%d", vnetSTUNServerIP, vnetSTUNServerPort))
	if err != nil {
		return nil, err
	}
	server, err := turn.NewServer(turn.ServerConfig{
		AuthHandler: func(ra *turn.RequestAttributes) (userID string, key []byte, ok bool) {
			if pw, found := credMap[ra.Username]; found {
				return ra.Username, turn.GenerateAuthKey(ra.Username, ra.Realm, pw), true
			}

			return "", nil, false
		},
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: wanNetPacketConn, RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: net.ParseIP(vnetSTUNServerIP), Address: "0.0.0.0", Net: wanNet}}},
		Realm:             "pion.ly",
		LoggerFactory:     loggerFactory,
	})
	if err != nil {
		return nil, err
	}

	return server, err
}

func connectWithVNet(t *testing.T, aAgent, bAgent *Agent, options ...[]GatherOption) (*Conn, *Conn) {
	t.Helper()
	gatherAndExchangeCandidates(t, aAgent, bAgent, options...)

	// Manual signaling
	aUfrag, aPwd, err := aAgent.GetLocalUserCredentials()
	require.NoError(t, err)

	bUfrag, bPwd, err := bAgent.GetLocalUserCredentials()
	require.NoError(t, err)

	accepted := make(chan struct{})
	var aConn *Conn

	go func() {
		var acceptErr error
		aConn, acceptErr = aAgent.Accept(context.TODO(), bUfrag, bPwd)
		require.NoError(t, acceptErr)
		close(accepted)
	}()

	bConn, err := bAgent.Dial(context.TODO(), aUfrag, aPwd)
	require.NoError(t, err)

	// Ensure accepted
	<-accepted

	return aConn, bConn
}

type agentTestConfig struct {
	urls                 []*stun.URI
	rewriteCandidateType CandidateType
}

func pipeWithVNet(t *testing.T, vnet *virtualNet, a0TestConfig, a1TestConfig *agentTestConfig) (*Conn, *Conn) {
	t.Helper()
	aNotifier, aConnected := onConnected()
	bNotifier, bConnected := onConnected()
	cfg0GatherOptions := []GatherOption{WithURLs(a0TestConfig.urls), WithNetworkTypes(supportedNetworkTypes())}
	cfg0 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(vnet.net0)}
	if a0TestConfig.rewriteCandidateType != CandidateTypeUnspecified {
		cfg0 = append(cfg0, WithAddressRewriteRules(AddressRewriteRule{External: []string{vnetGlobalIPA}, AsCandidateType: a0TestConfig.rewriteCandidateType}))
	}

	aAgent, err := NewAgent(cfg0...)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, aAgent.Close()) })
	require.NoError(t, aAgent.OnConnectionStateChange(aNotifier))
	cfg1GatherOptions := []GatherOption{WithURLs(a1TestConfig.urls), WithNetworkTypes(supportedNetworkTypes())}
	cfg1 := []AgentOption{WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(vnet.net1)}
	if a1TestConfig.rewriteCandidateType != CandidateTypeUnspecified {
		cfg1 = append(cfg1, WithAddressRewriteRules(AddressRewriteRule{External: []string{vnetGlobalIPB}, AsCandidateType: a1TestConfig.rewriteCandidateType}))
	}

	bAgent, err := NewAgent(cfg1...)
	require.NoError(t, err)

	t.Cleanup(func() { require.NoError(t, bAgent.Close()) })
	require.NoError(t, bAgent.OnConnectionStateChange(bNotifier))

	aConn, bConn := connectWithVNet(t, aAgent, bAgent, cfg0GatherOptions, cfg1GatherOptions)

	// Ensure pair selected
	// Note: this assumes ConnectionStateConnected is thrown after selecting the final pair
	<-aConnected
	<-bConnected

	return aConn, bConn
}

func pipeWithVNetUsingOptions(t *testing.T, opts0, opts1 []AgentOption, options ...[]GatherOption) (*Conn, *Conn) {
	t.Helper()

	aNotifier, aConnected := onConnected()
	bNotifier, bConnected := onConnected()

	aAgent, err := NewAgent(opts0...)
	require.NoError(t, err)
	if err = aAgent.OnConnectionStateChange(aNotifier); err != nil {
		require.NoError(t, err)
	}

	bAgent, err := NewAgent(opts1...)
	require.NoError(t, err)
	if err = bAgent.OnConnectionStateChange(bNotifier); err != nil {
		require.NoError(t, err)
	}

	t.Cleanup(func() {
		require.NoError(t, aAgent.Close(), "failed to close agent0")
		require.NoError(t, bAgent.Close(), "failed to close agent1")
	})

	aConn, bConn := connectWithVNet(t, aAgent, bAgent, options...)

	<-aConnected
	<-bConnected

	return aConn, bConn
}

func closePipe(tb testing.TB, ca *Conn, cb *Conn) {
	tb.Helper()

	require.NoError(tb, ca.Close())
	require.NoError(tb, cb.Close())
}

func TestConnectivityVNet(t *testing.T) {
	defer test.CheckRoutines(t)()

	stunServerURL := &stun.URI{Scheme: stun.SchemeTypeSTUN, Host: vnetSTUNServerIP, Port: vnetSTUNServerPort, Proto: stun.ProtoTypeUDP}

	turnServerURL := &stun.URI{Scheme: stun.SchemeTypeTURN, Host: vnetSTUNServerIP, Port: vnetSTUNServerPort, Username: "user", Password: "pass", Proto: stun.ProtoTypeUDP}

	t.Run("Full-cone NATs on both ends", func(t *testing.T) {
		loggerFactory := logging.NewDefaultLoggerFactory()
		log := loggerFactory.NewLogger("test")

		// buildVNet with a Full-cone NATs both LANs
		natType := &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent}
		vnet, err := buildVNet(natType, natType)

		require.NoError(t, err, "should succeed")
		defer vnet.close()

		log.Debug("Connecting...")
		a0TestConfig := &agentTestConfig{urls: []*stun.URI{stunServerURL}}
		a1TestConfig := &agentTestConfig{urls: []*stun.URI{stunServerURL}}
		ca, cb := pipeWithVNet(t, vnet, a0TestConfig, a1TestConfig)
		defer closePipe(t, ca, cb)

		time.Sleep(1 * time.Second)
	})

	t.Run("Symmetric NATs on both ends", func(t *testing.T) {
		loggerFactory := logging.NewDefaultLoggerFactory()
		log := loggerFactory.NewLogger("test")

		// buildVNet with a Symmetric NATs for both LANs
		natType := &vnet.NATType{MappingBehavior: vnet.EndpointAddrPortDependent, FilteringBehavior: vnet.EndpointAddrPortDependent}
		vnet, err := buildVNet(natType, natType)

		require.NoError(t, err, "should succeed")
		defer vnet.close()

		log.Debug("Connecting...")
		a0TestConfig := &agentTestConfig{urls: []*stun.URI{stunServerURL, turnServerURL}}
		a1TestConfig := &agentTestConfig{urls: []*stun.URI{stunServerURL}}
		ca, cb := pipeWithVNet(t, vnet, a0TestConfig, a1TestConfig)
		defer closePipe(t, ca, cb)
	})

	t.Run("1:1 NAT with host candidate vs Symmetric NATs", func(t *testing.T) {
		loggerFactory := logging.NewDefaultLoggerFactory()
		log := loggerFactory.NewLogger("test")

		// Agent0 is behind 1:1 NAT
		natType0 := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
		// Agent1 is behind a symmetric NAT
		natType1 := &vnet.NATType{MappingBehavior: vnet.EndpointAddrPortDependent, FilteringBehavior: vnet.EndpointAddrPortDependent}
		vnet, err := buildVNet(natType0, natType1)

		require.NoError(t, err, "should succeed")
		defer vnet.close()

		log.Debug("Connecting...")
		a0TestConfig := &agentTestConfig{
			urls:                 []*stun.URI{},
			rewriteCandidateType: CandidateTypeHost, // Use 1:1 NAT IP as a host candidate
		}
		a1TestConfig := &agentTestConfig{urls: []*stun.URI{}}
		ca, cb := pipeWithVNet(t, vnet, a0TestConfig, a1TestConfig)
		defer closePipe(t, ca, cb)
	})

	t.Run("1:1 NAT with srflx candidate vs Symmetric NATs", func(t *testing.T) {
		loggerFactory := logging.NewDefaultLoggerFactory()
		log := loggerFactory.NewLogger("test")

		// Agent0 is behind 1:1 NAT
		natType0 := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
		// Agent1 is behind a symmetric NAT
		natType1 := &vnet.NATType{MappingBehavior: vnet.EndpointAddrPortDependent, FilteringBehavior: vnet.EndpointAddrPortDependent}
		vnet, err := buildVNet(natType0, natType1)

		require.NoError(t, err, "should succeed")
		defer vnet.close()

		log.Debug("Connecting...")
		a0TestConfig := &agentTestConfig{
			urls:                 []*stun.URI{},
			rewriteCandidateType: CandidateTypeServerReflexive, // Use 1:1 NAT IP as a srflx candidate
		}
		a1TestConfig := &agentTestConfig{urls: []*stun.URI{}}
		ca, cb := pipeWithVNet(t, vnet, a0TestConfig, a1TestConfig)
		defer closePipe(t, ca, cb)
	})
}

func TestConnectivityVNetWithAddressRewriteRuleOptions(t *testing.T) {
	defer test.CheckRoutines(t)()

	for _, candidateType := range []CandidateType{CandidateTypeHost, CandidateTypeServerReflexive} {
		t.Run(candidateType.String(), func(t *testing.T) {
			natType0 := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
			natType1 := &vnet.NATType{MappingBehavior: vnet.EndpointAddrPortDependent, FilteringBehavior: vnet.EndpointAddrPortDependent}
			virtualNet, err := buildVNet(natType0, natType1)
			require.NoError(t, err)
			defer virtualNet.close()
			agent0OptsGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
			agent0Opts := []AgentOption{
				WithNet(virtualNet.net0), WithMulticastDNSMode(MulticastDNSModeDisabled),
				WithAddressRewriteRules(AddressRewriteRule{External: []string{vnetGlobalIPA}, AsCandidateType: candidateType}),
			}
			agent1OptsGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
			agent1Opts := []AgentOption{WithNet(virtualNet.net1), WithMulticastDNSMode(MulticastDNSModeDisabled)}
			ca, cb := pipeWithVNetUsingOptions(t, agent0Opts, agent1Opts, agent0OptsGatherOptions, agent1OptsGatherOptions)
			closePipe(t, ca, cb)
		})
	}
}

func TestAddressRewriteSystem(t *testing.T) { //nolint:cyclop,maintidx
	defer test.CheckRoutines(t)()

	natType := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
	virtualNet, err := buildVNet(natType, &vnet.NATType{})
	require.NoError(t, err)
	defer virtualNet.close()

	gather := func(t *testing.T, candidateTypes []CandidateType, rules []AddressRewriteRule, urls []*stun.URI, extra ...AgentOption) []Candidate {
		t.Helper()
		optionsGatherOptions := []GatherOption{
			WithNetworkTypes([]NetworkType{NetworkTypeUDP4}),
			WithCandidateTypes(candidateTypes),
			WithURLs(urls),
		}
		options := []AgentOption{
			WithNet(virtualNet.net0),
			WithMulticastDNSMode(MulticastDNSModeDisabled),
			WithAddressRewriteRules(rules...),
		}
		agent, agentErr := NewAgent(append(options, extra...)...)
		require.NoError(t, agentErr)

		defer func() { require.NoError(t, agent.Close()) }()

		candidates := gatherForRewriteTest(t, agent, optionsGatherOptions...)
		for _, candidate := range candidates {
			copied, copyErr := candidate.copy()
			require.NoError(t, copyErr)
			require.Equal(t, candidate.Marshal(), copied.Marshal())
			require.Equal(t, candidate.NetworkType(), copied.NetworkType())
			for _, rule := range rules {
				if rule.NewPort != 0 {
					require.Equal(t, rule.NewPort, candidate.Port())
				}
			}
		}

		return candidates
	}

	addresses := func(candidates []Candidate, candidateType CandidateType) []string {
		result := make([]string, 0, len(candidates))
		for _, candidate := range candidates {
			if candidate.Type() == candidateType {
				result = append(result, candidate.Address())
			}
		}

		return result
	}
	type rewriteCase struct {
		name     string
		rule     AddressRewriteRule
		expected []string
	}
	rewriteCases := func(candidateType CandidateType, original, replacement, addition, filtered string) []rewriteCase {
		return []rewriteCase{
			{name: "FQDN", rule: AddressRewriteRule{External: []string{"relay.example"}, AsCandidateType: candidateType, Mode: AddressRewriteReplace, NewPort: 54321}, expected: []string{"relay.example"}},
			{name: "replace", rule: AddressRewriteRule{External: []string{replacement}, AsCandidateType: candidateType, Mode: AddressRewriteReplace}, expected: []string{replacement}},
			{name: "append", rule: AddressRewriteRule{External: []string{addition}, AsCandidateType: candidateType, Mode: AddressRewriteAppend}, expected: []string{original, addition}},
			{name: "replace with filtered external", rule: AddressRewriteRule{External: []string{filtered}, AsCandidateType: candidateType, Mode: AddressRewriteReplace, Networks: []NetworkType{NetworkTypeUDP4}}},
			{name: "append with filtered external", rule: AddressRewriteRule{External: []string{filtered}, AsCandidateType: candidateType, Mode: AddressRewriteAppend, Networks: []NetworkType{NetworkTypeUDP4}}, expected: []string{original}},
			{name: "unmatched", rule: AddressRewriteRule{External: []string{replacement}, Local: "192.0.2.1", AsCandidateType: candidateType}, expected: []string{original}},
		}
	}

	t.Run("host gathering", func(t *testing.T) {
		tests := []struct {
			name     string
			rules    []AddressRewriteRule
			expected []string
		}{
			{name: "append", rules: []AddressRewriteRule{{External: []string{"203.0.113.1", "relay.example"}, Local: vnetLocalIPA, AsCandidateType: CandidateTypeHost, Mode: AddressRewriteAppend}}, expected: []string{vnetLocalIPA, "203.0.113.1", "relay.example"}},
			{name: "replace with filtered external drops", rules: []AddressRewriteRule{{External: []string{"2001:db8::1"}, AsCandidateType: CandidateTypeHost, Mode: AddressRewriteReplace, Networks: []NetworkType{NetworkTypeUDP4}}}},
			{name: "append with filtered external keeps", rules: []AddressRewriteRule{{External: []string{"2001:db8::2"}, AsCandidateType: CandidateTypeHost, Mode: AddressRewriteAppend, Networks: []NetworkType{NetworkTypeUDP4}}}, expected: []string{vnetLocalIPA}},
			{name: "interface and CIDR scoped", rules: []AddressRewriteRule{{External: []string{"203.0.113.2"}, Iface: "eth0", CIDR: vnetLocalIPA + "/" + vnetLocalSubnetMaskA, AsCandidateType: CandidateTypeHost, Mode: AddressRewriteReplace, Networks: []NetworkType{NetworkTypeUDP4}}}, expected: []string{"203.0.113.2"}},
			{name: "nonmatching interface", rules: []AddressRewriteRule{{External: []string{"203.0.113.3"}, Iface: "missing", AsCandidateType: CandidateTypeHost}}, expected: []string{vnetLocalIPA}},
			{name: "nonmatching CIDR", rules: []AddressRewriteRule{{External: []string{"203.0.113.4"}, CIDR: "10.0.0.0/8", AsCandidateType: CandidateTypeHost}}, expected: []string{vnetLocalIPA}},
			{name: "filtered network family", rules: []AddressRewriteRule{{External: []string{"203.0.113.5"}, AsCandidateType: CandidateTypeHost, Networks: []NetworkType{NetworkTypeUDP6}}}, expected: []string{vnetLocalIPA}},
		}

		for _, testCase := range tests {
			t.Run(testCase.name, func(t *testing.T) {
				candidates := gather(t, []CandidateType{CandidateTypeHost}, testCase.rules, nil)
				require.ElementsMatch(t, testCase.expected, addresses(candidates, CandidateTypeHost))
			})
		}
	})

	t.Run("mapped srflx gathering", func(t *testing.T) {
		tests := []struct {
			name     string
			rule     AddressRewriteRule
			expected []string
		}{
			{name: "multiple replacements", rule: AddressRewriteRule{External: []string{"203.0.113.10", "203.0.113.11", "relay.example"}, AsCandidateType: CandidateTypeServerReflexive, Mode: AddressRewriteReplace}, expected: []string{"203.0.113.10", "203.0.113.11", "relay.example"}},
			{name: "replace with filtered external", rule: AddressRewriteRule{External: []string{"2001:db8::10"}, AsCandidateType: CandidateTypeServerReflexive, Mode: AddressRewriteReplace, Networks: []NetworkType{NetworkTypeUDP4}}},
			{name: "append with filtered external", rule: AddressRewriteRule{External: []string{"2001:db8::11"}, AsCandidateType: CandidateTypeServerReflexive, Mode: AddressRewriteAppend, Networks: []NetworkType{NetworkTypeUDP4}}, expected: []string{"0.0.0.0"}},
			{name: "unmatched rule", rule: AddressRewriteRule{External: []string{"203.0.113.12"}, Local: "192.0.2.1", AsCandidateType: CandidateTypeServerReflexive}, expected: []string{"0.0.0.0"}},
		}

		for _, testCase := range tests {
			t.Run(testCase.name, func(t *testing.T) {
				candidates := gather(t, []CandidateType{CandidateTypeServerReflexive}, []AddressRewriteRule{testCase.rule}, nil)
				require.ElementsMatch(t, testCase.expected, addresses(candidates, CandidateTypeServerReflexive))
				for _, candidate := range candidates {
					require.Equal(t, CandidateTypeServerReflexive, candidate.Type())
					related, ok := candidate.GetExtension("raddr")
					require.True(t, ok)
					require.NotEmpty(t, related.Value)
					require.Positive(t, candidate.Port())
					port, ok := candidate.GetExtension("rport")
					require.True(t, ok)
					require.Equal(t, strconv.Itoa(candidate.Port()), port.Value)
				}
			})
		}
	})

	t.Run("relay gathering", func(t *testing.T) {
		turnURL := &stun.URI{Scheme: stun.SchemeTypeTURN, Host: vnetSTUNServerIP, Port: vnetSTUNServerPort, Username: "user", Password: "pass", Proto: stun.ProtoTypeUDP}
		tests := rewriteCases(CandidateTypeRelay, vnetSTUNServerIP, "203.0.113.20", "203.0.113.21", "2001:db8::20")

		for _, testCase := range tests {
			t.Run(testCase.name, func(t *testing.T) {
				candidates := gather(t, []CandidateType{CandidateTypeRelay}, []AddressRewriteRule{testCase.rule}, []*stun.URI{turnURL})
				require.ElementsMatch(t, testCase.expected, addresses(candidates, CandidateTypeRelay))
			})
		}
	})

	t.Run("host gathering through UDP mux", func(t *testing.T) {
		packetConn, listenErr := virtualNet.net0.ListenPacket("udp4", net.JoinHostPort(vnetLocalIPA, "0"))
		require.NoError(t, listenErr)
		mux, err := NewUDPMuxDefault(UDPMuxParams{UDPConn: packetConn, Net: virtualNet.net0})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, mux.Close()) })

		tests := rewriteCases(CandidateTypeHost, vnetLocalIPA, "203.0.113.23", "203.0.113.24", "2001:db8::23")

		for _, testCase := range tests {
			t.Run(testCase.name, func(t *testing.T) {
				candidates := gather(t, []CandidateType{CandidateTypeHost}, []AddressRewriteRule{testCase.rule}, nil, WithUDPMux(mux))
				require.ElementsMatch(t, testCase.expected, addresses(candidates, CandidateTypeHost))
			})
		}
	})

	t.Run("configuration validation", func(t *testing.T) {
		tests := []struct {
			name  string
			rule  AddressRewriteRule
			extra []GatherOption
			err   error
		}{
			{name: "invalid external", rule: AddressRewriteRule{External: []string{"invalid"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "FQDNs", rule: AddressRewriteRule{External: []string{"foo.com", "relay.example.technology", "relay.example.", "xn--bcher-kva.example", "relay.xn--p1ai"}}},
			{name: "leading hyphen", rule: AddressRewriteRule{External: []string{"-foo.example"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "trailing hyphen", rule: AddressRewriteRule{External: []string{"foo-.example"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "empty label", rule: AddressRewriteRule{External: []string{"foo..example"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "double trailing dot", rule: AddressRewriteRule{External: []string{"foo.example.."}}, err: ErrInvalidAddressRewriteMapping},
			{name: "underscore", rule: AddressRewriteRule{External: []string{"foo_bar.example"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "hostname with port", rule: AddressRewriteRule{External: []string{"foo.example:3478"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "invalid IPv4", rule: AddressRewriteRule{External: []string{"999.999.999.999"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "long label", rule: AddressRewriteRule{External: []string{strings.Repeat("a", 64) + ".example"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "long hostname", rule: AddressRewriteRule{External: []string{strings.Repeat("abc.", 64) + "example"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "invalid external after valid entry", rule: AddressRewriteRule{External: []string{"203.0.113.1", "invalid"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "empty external", rule: AddressRewriteRule{}, err: ErrInvalidAddressRewriteMapping},
			{name: "blank external", rule: AddressRewriteRule{External: []string{" "}}, err: ErrInvalidAddressRewriteMapping},
			{name: "legacy slash syntax", rule: AddressRewriteRule{External: []string{"203.0.113.1/192.0.2.1"}}, err: ErrInvalidAddressRewriteMapping},
			{name: "invalid local", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, Local: "invalid"}, err: ErrInvalidAddressRewriteMapping},
			{name: "invalid CIDR", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, CIDR: "invalid"}, err: ErrInvalidAddressRewriteMapping},
			{name: "local outside CIDR", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, Local: vnetLocalIPA, CIDR: "10.0.0.0/8"}, err: ErrInvalidAddressRewriteMapping},
			{name: "invalid mode", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, Mode: AddressRewriteMode(99)}, err: ErrInvalidAddressRewriteMapping},
			{name: "peer reflexive", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, AsCandidateType: CandidateTypePeerReflexive}, err: ErrUnsupportedAddressRewriteCandidateType},
			{name: "host candidates disabled", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, AsCandidateType: CandidateTypeHost}, extra: []GatherOption{WithCandidateTypes([]CandidateType{CandidateTypeRelay})}, err: ErrIneffectiveAddressRewriteHost},
			{name: "srflx candidates disabled", rule: AddressRewriteRule{External: []string{"203.0.113.1"}, AsCandidateType: CandidateTypeServerReflexive}, extra: []GatherOption{WithCandidateTypes([]CandidateType{CandidateTypeHost})}, err: ErrIneffectiveAddressRewriteSrflx},
		}

		for _, testCase := range tests {
			t.Run(testCase.name, func(t *testing.T) {
				options := []AgentOption{
					WithNet(virtualNet.net0),
					WithMulticastDNSMode(MulticastDNSModeDisabled),
					WithAddressRewriteRules(testCase.rule),
				}
				agent, agentErr := NewAgent(options...)
				if agent != nil {
					if len(testCase.extra) > 0 {
						agentErr = agent.validateGatherConfig(mustGatherConfig(t, testCase.extra...))
					}
					require.NoError(t, agent.Close())
				}
				require.ErrorIs(t, agentErr, testCase.err)
				require.Equal(t, testCase.err == nil || len(testCase.extra) > 0, agent != nil)
			})
		}
	})

	t.Run("mDNS incompatibility", func(t *testing.T) {
		// Check after initialization, which disables mDNS if multicast is unavailable.
		agent := &Agent{mDNSMode: MulticastDNSModeQueryAndGather, addressRewriteRules: []AddressRewriteRule{{External: []string{"203.0.113.1"}, AsCandidateType: CandidateTypeHost}}}
		require.ErrorIs(t, applyAddressRewriteMapping(agent), ErrMulticastDNSWithAddressRewrite)
	})

	t.Run("IPv6 and family selection", func(t *testing.T) {
		tests := []AddressRewriteRule{
			{External: []string{"2001:db8::50"}, Local: "2001:db8::1", CIDR: "2001:db8::/64", Networks: []NetworkType{NetworkTypeUDP6}},
			{External: []string{" 203.0.113.50 ", "203.0.113.50"}, Networks: []NetworkType{NetworkType(99)}},
		}

		for _, rule := range tests {
			agent, agentErr := NewAgent(WithNet(virtualNet.net0), WithMulticastDNSMode(MulticastDNSModeDisabled), WithAddressRewriteRules(rule))
			require.NoError(t, agentErr)
			require.NoError(t, agent.Close())
		}

		agent, agentErr := NewAgent(WithNet(virtualNet.net0), WithMulticastDNSMode(MulticastDNSModeDisabled), WithAddressRewriteRules())
		require.NoError(t, agentErr)
		require.NoError(t, agent.Close())
	})
}

func TestConnectivityVNetNAT1To1SharedFoundation(t *testing.T) {
	defer test.CheckRoutines(t)()

	natType0 := &vnet.NATType{Mode: vnet.NATModeNAT1To1}
	natType1 := &vnet.NATType{}

	vnet, err := buildVNet(natType0, natType1)
	require.NoError(t, err)
	defer vnet.close()
	agentGatherOptions := []GatherOption{WithNetworkTypes([]NetworkType{NetworkTypeUDP4})}
	agent, err := NewAgent(
		WithNet(vnet.net0),
		WithMulticastDNSMode(MulticastDNSModeDisabled),
		WithAddressRewriteRules(AddressRewriteRule{External: []string{vnetGlobalIPA}, AsCandidateType: CandidateTypeHost}, AddressRewriteRule{External: []string{vnetGlobalIPA}, AsCandidateType: CandidateTypeServerReflexive}),
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, agent.Close())
	}()

	require.NoError(t, agent.OnCandidate(func(Candidate) {}))
	require.NoError(t, agent.Gather(agentGatherOptions...))

	require.Eventually(t, func() bool {
		state, stateErr := agent.GetGatheringState()
		require.NoError(t, stateErr)

		return state == GatheringStateComplete
	}, time.Second, 10*time.Millisecond)

	foundationSeen := make(map[string]struct{})
	typeCount := make(map[CandidateType]int)

	for _, candidates := range agent.localCandidates {
		for _, cand := range candidates {
			if cand.Address() != vnetGlobalIPA {
				continue
			}

			if cand.Type() != CandidateTypeHost && cand.Type() != CandidateTypeServerReflexive {
				continue
			}

			foundation := cand.Foundation()
			_, dup := foundationSeen[foundation]
			require.Falsef(t, dup, "duplicate foundation %s for %s candidate", foundation, cand.Type())
			foundationSeen[foundation] = struct{}{}
			typeCount[cand.Type()]++
		}
	}

	require.Equal(t, 1, typeCount[CandidateTypeHost], "expected exactly one host candidate for %s", vnetGlobalIPA)
	require.Equal(t, 1, typeCount[CandidateTypeServerReflexive], "expected exactly one srflx candidate for %s", vnetGlobalIPA)
}

// TestDisconnectedToConnected requires that an agent can go to disconnected,
// and then return to connected successfully.
func TestDisconnectedToConnected(t *testing.T) {
	defer test.CheckRoutines(t)()

	defer test.TimeOut(time.Second * 10).Stop()

	loggerFactory := logging.NewDefaultLoggerFactory()

	// Create a network with two interfaces
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "0.0.0.0/0", LoggerFactory: loggerFactory})
	require.NoError(t, err)

	var dropAllData atomic.Bool
	wan.AddChunkFilter(func(vnet.Chunk) bool {
		return !dropAllData.Load()
	})

	net0, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.1"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net0))

	net1, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"192.168.0.2"}})
	require.NoError(t, err)
	require.NoError(t, wan.AddNet(net1))

	require.NoError(t, wan.Start())

	disconnectTimeout := time.Second
	keepaliveInterval := time.Millisecond * 20
	// Create two agents and connect them
	controllingAgentGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	controllingAgent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net0), WithDisconnectedTimeout(disconnectTimeout), WithKeepaliveInterval(keepaliveInterval), WithCheckInterval(keepaliveInterval))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, controllingAgent.Close())
	}()
	controlledAgentGatherOptions := []GatherOption{WithNetworkTypes(supportedNetworkTypes())}
	controlledAgent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithNet(net1), WithDisconnectedTimeout(disconnectTimeout), WithKeepaliveInterval(keepaliveInterval), WithCheckInterval(keepaliveInterval))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, controlledAgent.Close())
	}()

	controllingStateChanges := make(chan ConnectionState, 100)
	require.NoError(t, controllingAgent.OnConnectionStateChange(func(c ConnectionState) {
		controllingStateChanges <- c
	}))

	controlledStateChanges := make(chan ConnectionState, 100)
	require.NoError(t, controlledAgent.OnConnectionStateChange(func(c ConnectionState) {
		controlledStateChanges <- c
	}))

	connectWithVNet(t, controllingAgent, controlledAgent, controllingAgentGatherOptions, controlledAgentGatherOptions)
	blockUntilStateSeen := func(expectedState ConnectionState, stateQueue chan ConnectionState) {
		for s := range stateQueue {
			if s == expectedState {
				return
			}
		}
	}

	// Assert we have gone to connected
	blockUntilStateSeen(ConnectionStateConnected, controllingStateChanges)
	blockUntilStateSeen(ConnectionStateConnected, controlledStateChanges)

	// Drop all packets, and block until we have gone to disconnected
	dropAllData.Store(true)
	blockUntilStateSeen(ConnectionStateDisconnected, controllingStateChanges)
	blockUntilStateSeen(ConnectionStateDisconnected, controlledStateChanges)

	// Allow all packets through again, block until we have gone to connected
	dropAllData.Store(false)
	blockUntilStateSeen(ConnectionStateConnected, controllingStateChanges)
	blockUntilStateSeen(ConnectionStateConnected, controlledStateChanges)

	require.NoError(t, wan.Stop())
}

func TestHandleFQDNRemote(t *testing.T) {
	defer test.CheckRoutines(t)()
	defer test.TimeOut(time.Second * 30).Stop()

	t.Run("rejected", func(t *testing.T) {
		for _, scenario := range []string{"lookup error", "no addresses", "stale generation", "closed agent"} {
			t.Run(scenario, func(t *testing.T) {
				agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
				require.NoError(t, err)
				defer func() { require.NoError(t, agent.Close()) }()

				candidate, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "remote.invalid", Port: 1234, Component: 1})
				require.NoError(t, err)
				agent.lookupNetIP = func(_ context.Context, network, host string) ([]netip.Addr, error) {
					require.Equal(t, "ip4", network)
					require.Equal(t, candidate.Address(), host)
					switch scenario {
					case "lookup error":
						return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
					case "no addresses":
						return nil, nil
					case "stale generation":
						agent.remoteCandidateGeneration.Add(1)
					case "closed agent":
						require.NoError(t, agent.Close())
					}

					return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
				}

				agent.resolveAndAddFQDNCandidate(candidate, agent.remoteCandidateGeneration.Load())
				candidates, err := agent.GetRemoteCandidates()
				if scenario == "closed agent" {
					require.ErrorIs(t, err, ErrClosed)
				} else {
					require.NoError(t, err)
				}
				require.Empty(t, candidates)
			})
		}
	})

	t.Run("connected", func(t *testing.T) {
		lookupNetIP := func(_ context.Context, _, host string) ([]netip.Addr, error) {
			addr, ok := map[string]netip.Addr{
				"webrtc-server.bar.com": netip.MustParseAddr(vnetGlobalIPA),
				"webrtc-server.foo.com": netip.MustParseAddr(vnetGlobalIPB),
			}[host]
			if !ok {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}

			return []netip.Addr{addr}, nil
		}

		vent, err := buildVNet(
			&vnet.NATType{Mode: vnet.NATModeNAT1To1},
			&vnet.NATType{Mode: vnet.NATModeNAT1To1},
		)
		require.NoError(t, err, "should succeed")
		defer vent.close()

		aAgent, err := NewAgent(
			WithMulticastDNSMode(MulticastDNSModeDisabled),
			WithAddressRewriteRules(AddressRewriteRule{External: []string{"webrtc-server.bar.com"}, AsCandidateType: CandidateTypeHost}),
			WithNet(vent.net0),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, aAgent.Close()) }()

		aAgent.lookupNetIP = lookupNetIP

		bAgent, err := NewAgent(
			WithMulticastDNSMode(MulticastDNSModeDisabled),
			WithNet(vent.net1),
			WithAddressRewriteRules(AddressRewriteRule{External: []string{"webrtc-server.foo.com"}, AsCandidateType: CandidateTypeHost}),
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, bAgent.Close()) }()
		bAgent.lookupNetIP = lookupNetIP

		gatherOptions := []GatherOption{
			WithCandidateTypes([]CandidateType{CandidateTypeHost}),
			WithNetworkTypes([]NetworkType{NetworkTypeUDP4}),
		}
		connectWithVNet(t, bAgent, aAgent, gatherOptions, gatherOptions)

		aPair, err := aAgent.GetSelectedCandidatePair()
		require.NoError(t, err)
		require.NotNil(t, aPair)
		require.Equal(t, "webrtc-server.foo.com", aPair.Remote.Address())
		require.Equal(t, netip.MustParseAddr(vnetGlobalIPB), aPair.Remote.addrPort().Addr())
		bPair, err := bAgent.GetSelectedCandidatePair()
		require.NoError(t, err)
		require.NotNil(t, bPair)
		require.Equal(t, "webrtc-server.bar.com", bPair.Remote.Address())
		require.Equal(t, netip.MustParseAddr(vnetGlobalIPA), bPair.Remote.addrPort().Addr())
	})
}

// Agent.Write should use the best valid pair if a selected pair is not yet available.

func newHostRemote(t *testing.T) *CandidateHost {
	t.Helper()

	remoteHostConfig := &CandidateHostConfig{Network: "udp", Address: "1.2.3.5", Port: 12350, Component: 1}
	hostRemote, err := NewCandidateHost(remoteHostConfig)
	require.NoError(t, err)

	return hostRemote
}

func newPrflxRemote(t *testing.T) *CandidatePeerReflexive {
	t.Helper()

	prflxConfig := &CandidatePeerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19217, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43211"}}}
	prflxRemote, err := NewCandidatePeerReflexive(prflxConfig)
	require.NoError(t, err)

	return prflxRemote
}

func newSrflxRemote(t *testing.T) *CandidateServerReflexive {
	t.Helper()

	srflxConfig := &CandidateServerReflexiveConfig{Network: "udp", Address: "10.10.10.2", Port: 19218, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43212"}}}
	srflxRemote, err := NewCandidateServerReflexive(srflxConfig)
	require.NoError(t, err)

	return srflxRemote
}

func newRelayRemote(t *testing.T) *CandidateRelay {
	t.Helper()

	relayConfig := &CandidateRelayConfig{Network: "udp", Address: "1.2.3.4", Port: 12340, Component: 1, Extensions: []CandidateExtension{{Key: "raddr", Value: "4.3.2.1"}, {Key: "rport", Value: "43210"}}}
	relayRemote, err := NewCandidateRelay(relayConfig)
	require.NoError(t, err)

	return relayRemote
}

func newHostLocal(t *testing.T) *CandidateHost {
	t.Helper()

	localHostConfig := &CandidateHostConfig{Network: "udp", Address: "192.168.1.1", Port: 19216, Component: 1}
	hostLocal, err := NewCandidateHost(localHostConfig)
	require.NoError(t, err)

	return hostLocal
}

func TestConsentNotEnforcedForICELite(t *testing.T) {
	agent := &Agent{lite: true}
	pair := makeCandidatePair(t)
	agent.selectedPair.Store(pair)
	pair.consentStartedAt = time.Now().Add(-time.Hour)
	require.Zero(t, agent.nextConsentDeadline())
	require.False(t, agent.consentExpired(pair))
}

func TestConsentExpiry(t *testing.T) {
	agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled), WithKeepaliveInterval(0),
		WithDisconnectedTimeout(0), WithFailedTimeout(0))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, agent.Close()) })
	failed := make(chan struct{})
	require.NoError(t, agent.OnConnectionStateChange(func(state ConnectionState) {
		if state == ConnectionStateFailed {
			close(failed)
		}
	}))
	require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
		local := newHostLocal(t)
		local.conn = &mockPacketConnWithCapture{}
		pair := agent.addPair(local, newHostRemote(t))
		pair.state = CandidatePairStateSucceeded
		agent.setRole(true)
		agent.setSelectedPair(pair)
		require.False(t, agent.consentExpired(pair))
		require.Equal(t, pair.consentStartedAt.Add(30*time.Second), agent.nextConsentDeadline())
		started := pair.consentStartedAt
		agent.setSelectedPair(pair)
		require.Equal(t, started, pair.consentStartedAt)

		// Only successful responses renew consent; traffic and reselection do not.
		pair.UpdateRoundTripTime(time.Millisecond)
		pair.lastResponseReceivedAt.Store(time.Now().Add(-30*time.Second + 100*time.Millisecond))
		deadline := agent.nextConsentDeadline()
		agent.userBindingRequestHandler = func(*stun.Message, Candidate, Candidate, *CandidatePair) bool { return true }
		agent.getSelector().HandleBindingRequest(stun.MustBuild(stun.BindingRequest, stun.TransactionID), local, pair.Remote)
		pair.Remote.seen(false)
		require.Equal(t, deadline, agent.nextConsentDeadline())
		require.True(t, agent.validateSelectedPair())
	}))
	go agent.connectivityChecks()
	agent.requestConnectivityCheck()
	select {
	case <-failed:
	case <-time.After(time.Second):
		require.FailNow(t, "consent timer did not fail the connection")
	}
}

func TestConsentRevocationIsPairScoped(t *testing.T) {
	agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()

	require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
		local := newHostLocal(t)
		selectedPackets := &mockPacketConnWithCapture{}
		local.conn = selectedPackets
		other, candidateErr := NewCandidateHost(&CandidateHostConfig{
			Network: "udp", Address: local.Address(), Port: local.Port() + 1, Component: 1,
		})
		require.NoError(t, candidateErr)
		packets := &mockPacketConnWithCapture{}
		other.conn = packets
		remote := newHostRemote(t)
		agent.remotePwd = "remote-password"
		request := stun.MustBuild(stun.BindingRequest, stun.TransactionID)
		response := stun.MustBuild(request, stun.BindingError,
			stun.ErrorCodeAttribute{Code: stun.CodeForbidden},
			stun.NewShortTermIntegrity(agent.remotePwd), stun.Fingerprint)
		// Unsolicited errors with no remote candidate or pair must be harmless.
		agent.handleInbound(response, local, remote.addrPort()) //nolint:contextcheck
		agent.addRemoteCandidate(remote)                        //nolint:contextcheck
		agent.handleInbound(response, local, remote.addrPort()) //nolint:contextcheck
		selected := agent.addPair(local, remote)
		backup := agent.addPair(other, remote)
		selected.state, backup.state = CandidatePairStateSucceeded, CandidatePairStateSucceeded
		selected.UpdateRoundTripTime(time.Millisecond)
		backup.UpdateRoundTripTime(time.Millisecond)
		agent.setSelectedPair(selected)
		agent.setRole(true)

		agent.sendBindingRequest(stun.MustBuild(stun.BindingRequest, stun.TransactionID), local, remote)
		agent.sendBindingRequest(request, other, remote)

		// Even a matching transaction from the right remote must arrive on the right local socket.
		agent.handleInbound(response, local, remote.addrPort()) //nolint:contextcheck
		require.False(t, backup.consentRevoked)
		require.Len(t, agent.pendingBindingRequests, 2)

		agent.handleInbound(response, other, remote.addrPort()) //nolint:contextcheck
		require.Equal(t, CandidatePairStateFailed, backup.state)
		require.Same(t, selected, agent.getSelectedPair())
		require.Len(t, agent.pendingBindingRequests, 1)

		// Late successes, new checks and nominations cannot revive the revoked pair.
		success := stun.MustBuild(request, stun.BindingSuccess,
			stun.NewShortTermIntegrity(agent.remotePwd), stun.Fingerprint)
		agent.handleInbound(success, other, remote.addrPort()) //nolint:contextcheck
		incoming := stun.MustBuild(stun.BindingRequest, stun.TransactionID,
			stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag), stun.NewShortTermIntegrity(agent.localPwd))
		agent.handleInbound(incoming, other, remote.addrPort()) //nolint:contextcheck
		require.Len(t, packets.sentPackets, 2)
		forbidden := &stun.Message{Raw: packets.sentPackets[1]}
		require.NoError(t, forbidden.Decode())
		require.Equal(t, stun.BindingError, forbidden.Type)
		var code stun.ErrorCodeAttribute
		require.NoError(t, code.GetFrom(forbidden))
		require.Equal(t, stun.CodeForbidden, code.Code)
		require.Equal(t, incoming.TransactionID, forbidden.TransactionID)
		require.NoError(t, stun.NewShortTermIntegrity(agent.localPwd).Check(forbidden))
		agent.sendBindingRequest(request, other, remote)
		agent.setSelectedPair(backup)
		require.Equal(t, CandidatePairStateFailed, backup.state)
		require.Len(t, agent.pendingBindingRequests, 1)
		require.Same(t, selected, agent.getSelectedPair())

		// Expired consent also sends 403, before failing the selected connection.
		selected.state = CandidatePairStateWaiting
		selected.lastResponseReceivedAt.Store(time.Now().Add(-31 * time.Second))
		agent.handleInbound(incoming, local, remote.addrPort()) //nolint:contextcheck
		require.Len(t, selectedPackets.sentPackets, 2, "notify the peer before failing the connection")
		require.Equal(t, ConnectionStateFailed, agent.connectionState)
	}))
}

func TestConsentExpirySurvivesStateChanges(t *testing.T) {
	for _, scenario := range []string{"role conflict", "custom selection"} {
		t.Run(scenario, func(t *testing.T) {
			agent, err := NewAgent(WithMulticastDNSMode(MulticastDNSModeDisabled))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, agent.Close()) })
			local, remote := newHostLocal(t), newHostRemote(t)
			local.conn = &mockPacketConnWithCapture{}
			pair := agent.addPair(local, remote)
			agent.setRole(true)
			if scenario == "role conflict" {
				pair.state = CandidatePairStateSucceeded
				pair.lastResponseReceivedAt.Store(time.Now().Add(-31 * time.Second))
				request := stun.MustBuild(stun.BindingRequest, stun.TransactionID, AttrControlling(agent.tieBreaker))
				agent.sendBindingRequest(request, local, remote)
				conflict := stun.MustBuild(request, stun.BindingError, stun.ErrorCodeAttribute{Code: stun.CodeRoleConflict},
					stun.NewShortTermIntegrity(agent.remotePwd), stun.Fingerprint)
				require.True(t, agent.handleInboundErrorResponse(remote, local, remote.addrPort(), conflict))
			} else {
				// Custom handlers can select a pair before its first successful response.
				agent.setSelectedPair(pair)
				pair.consentStartedAt = time.Now().Add(-31 * time.Second)
			}
			require.Equal(t, CandidatePairStateWaiting, pair.state)
			request := stun.MustBuild(stun.BindingRequest, stun.TransactionID)
			agent.sendBindingRequest(request, local, remote)
			success := stun.MustBuild(request, stun.BindingSuccess,
				stun.NewShortTermIntegrity(agent.remotePwd), stun.Fingerprint)
			require.False(t, agent.handleInboundResponse(remote, local, remote.addrPort(), success))
			require.True(t, pair.consentRevoked)
		})
	}
}

type recordingPacketConn struct {
	fakenet.MockPacketConn
	sent [][]byte
}

func (c *recordingPacketConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	c.sent = append(c.sent, append([]byte(nil), b...))

	return len(b), nil
}

func TestAgentRejectsRequestWithoutCredentials(t *testing.T) {
	const known = "172.17.0.3:999"
	username := stun.NewUsername("local:remote")
	integrity := stun.NewShortTermIntegrity("password")

	for _, tc := range []struct {
		name     string
		from     string
		setters  []stun.Setter
		rejected bool
	}{
		{"fingerprint only", known, []stun.Setter{stun.Fingerprint}, true},
		{"no integrity", known, []stun.Setter{username, stun.Fingerprint}, true},
		{"no username", known, []stun.Setter{integrity, stun.Fingerprint}, true},
		{"no fingerprint", known, nil, false},
		{"unknown remote", "172.17.0.4:999", []stun.Setter{stun.Fingerprint}, false},
		{"wrong username", known, []stun.Setter{username, integrity, stun.Fingerprint}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, err := NewAgent()
			require.NoError(t, err)
			defer func() {
				require.NoError(t, agent.Close())
			}()

			local, err := NewCandidateHost(&CandidateHostConfig{
				Network: "udp", Address: "192.168.0.2", Port: 777, Component: 1,
			})
			require.NoError(t, err)
			conn := &recordingPacketConn{}
			local.conn = conn

			remote, err := NewCandidateHost(&CandidateHostConfig{
				Network: "udp", Address: "172.17.0.3", Port: 999, Component: 1,
			})
			require.NoError(t, err)

			request, err := stun.Build(append([]stun.Setter{stun.BindingRequest, stun.TransactionID}, tc.setters...)...)
			require.NoError(t, err)

			var remotes []Candidate
			require.NoError(t, agent.loop.Run(agent.loop, func(_ context.Context) {
				agent.selector = &controllingSelector{agent: agent, log: agent.log}
				agent.remoteCandidates[local.NetworkType()] = []Candidate{remote}
				agent.handleInbound(request, local, netip.MustParseAddrPort(tc.from)) //nolint:contextcheck
				remotes = agent.remoteCandidates[local.NetworkType()]
			}))

			require.Len(t, remotes, 1)
			require.True(t, remote.LastReceived().IsZero())
			if !tc.rejected {
				require.Empty(t, conn.sent)

				return
			}
			want, err := stun.Build(request, stun.BindingError, stun.CodeBadRequest, stun.Fingerprint)
			require.NoError(t, err)
			require.Equal(t, [][]byte{want.Raw}, conn.sent)
		})
	}
}
