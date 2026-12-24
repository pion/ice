// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !js

package ice

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/pion/ice/v5/internal/fakenet"
	"github.com/pion/stun/v5"
	"github.com/pion/transport/v5/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testLocalUfrag  = "localufrag"
	testLocalPwd    = "localpwd"
	testRemoteUfrag = "remoteufrag"
	testRemotePwd   = "remotepwd"
)

// Mock packet conn that captures sent packets.
type mockPacketConnWithCapture struct {
	sentPackets [][]byte
	sentAddrs   []net.Addr
}

func (m *mockPacketConnWithCapture) ReadFrom([]byte) (n int, addr net.Addr, err error) {
	return 0, nil, nil
}

func (m *mockPacketConnWithCapture) WriteTo(b []byte, addr net.Addr) (n int, err error) {
	// Capture the packet
	packet := make([]byte, len(b))
	copy(packet, b)
	m.sentPackets = append(m.sentPackets, packet)
	m.sentAddrs = append(m.sentAddrs, addr)

	return len(b), nil
}

func (m *mockPacketConnWithCapture) Close() error                     { return nil }
func (m *mockPacketConnWithCapture) LocalAddr() net.Addr              { return nil }
func (m *mockPacketConnWithCapture) SetDeadline(time.Time) error      { return nil }
func (m *mockPacketConnWithCapture) SetReadDeadline(time.Time) error  { return nil }
func (m *mockPacketConnWithCapture) SetWriteDeadline(time.Time) error { return nil }

// createRenominationTestAgent creates a test agent with renomination enabled and returns local/remote candidates.
func createRenominationTestAgent(t *testing.T, controlling bool) (*Agent, Candidate, Candidate) {
	t.Helper()

	agent, err := NewAgent(WithRenomination(func() uint32 { return 1 }))
	assert.NoError(t, err)

	agent.setRole(controlling)

	local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
	assert.NoError(t, err)

	remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
	assert.NoError(t, err)

	return agent, local, remote
}

func TestNominationAttribute(t *testing.T) {
	t.Run("AddTo and GetFrom", func(t *testing.T) {
		m := &stun.Message{}
		attr := NominationAttribute{Value: 0x123456}

		err := attr.AddTo(m)
		assert.NoError(t, err)

		var parsed NominationAttribute
		err = parsed.GetFrom(m)
		assert.NoError(t, err)
		assert.Equal(t, uint32(0x123456), parsed.Value)
	})

	t.Run("24-bit value boundary", func(t *testing.T) {
		m := &stun.Message{}
		maxValue := uint32((1 << 24) - 1) // 24-bit max value
		attr := NominationAttribute{Value: maxValue}

		err := attr.AddTo(m)
		assert.NoError(t, err)

		var parsed NominationAttribute
		err = parsed.GetFrom(m)
		assert.NoError(t, err)
		assert.Equal(t, maxValue, parsed.Value)
	})

	t.Run("String representation", func(t *testing.T) {
		attr := NominationAttribute{Value: 12345}
		str := attr.String()
		assert.Contains(t, str, "NOMINATION")
		assert.Contains(t, str, "12345")
	})

	t.Run("Nomination helper function", func(t *testing.T) {
		attr := Nomination(42)
		assert.Equal(t, uint32(42), attr.Value)
	})
}

func TestRenominationConfiguration(t *testing.T) {
	nominationCounter := uint32(0)

	agent, err := NewAgent(WithRenomination(func() uint32 {
		nominationCounter++

		return nominationCounter
	}))
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, agent.Close())
	}()

	assert.True(t, agent.enableRenomination)
	assert.NotNil(t, agent.nominationValueGenerator)

	// Test nomination value generation
	value1 := agent.nominationValueGenerator()
	value2 := agent.nominationValueGenerator()
	assert.Equal(t, uint32(1), value1)
	assert.Equal(t, uint32(2), value2)
}

func TestControlledSelectorNominationAcceptance(t *testing.T) {
	agent, err := NewAgent(WithRenomination(DefaultNominationValueGenerator()))
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, agent.Close())
	}()

	selector := &controlledSelector{agent: agent, log: agent.log}
	selector.Start()

	// First nomination should be accepted
	nomination1 := uint32(5)
	assert.True(t, selector.shouldAcceptNomination(&nomination1))

	// Higher nomination should be accepted
	nomination2 := uint32(10)
	assert.True(t, selector.shouldAcceptNomination(&nomination2))

	// Lower nomination should be rejected
	nomination3 := uint32(7)
	assert.False(t, selector.shouldAcceptNomination(&nomination3))

	// Equal nomination should be rejected
	nomination4 := uint32(10)
	assert.False(t, selector.shouldAcceptNomination(&nomination4))

	// Nil nomination should be accepted (standard ICE)
	assert.True(t, selector.shouldAcceptNomination(nil))
}

func TestControlledSelectorNominationDisabled(t *testing.T) {
	config := []AgentOption{}

	agent, err := NewAgent(config...)
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, agent.Close())
	}()

	selector := &controlledSelector{agent: agent, log: agent.log}
	selector.Start()

	// Standard ICE nomination (no value) should be accepted
	assert.True(t, selector.shouldAcceptNomination(nil))

	// When controlling side uses renomination (sends nomination values),
	// controlled side should apply "last nomination wins" regardless of local config
	nomination1 := uint32(5)
	assert.True(t, selector.shouldAcceptNomination(&nomination1))

	nomination2 := uint32(3) // Lower value should be rejected
	assert.False(t, selector.shouldAcceptNomination(&nomination2))

	nomination3 := uint32(8) // Higher value should be accepted
	assert.True(t, selector.shouldAcceptNomination(&nomination3))
}

func TestRenominateRace(t *testing.T) {
	agent, err := NewAgent(WithRenomination(DefaultNominationValueGenerator()))
	require.NoError(t, err)
	defer func() { require.NoError(t, agent.Close()) }()
	agent.localUfrag, agent.remoteUfrag, agent.remotePwd = testLocalUfrag, testRemoteUfrag, testRemotePwd
	agent.setRole(true)

	newPair := func(port int) (Candidate, Candidate) {
		local, err := NewCandidateHost(&CandidateHostConfig{
			Network: "udp", Address: "127.0.0.1", Port: port, Component: ComponentRTP,
		})
		require.NoError(t, err)
		local.conn = &mockPacketConnWithCapture{}
		remote, err := NewCandidateHost(&CandidateHostConfig{
			Network: "udp", Address: "127.0.0.2", Port: port, Component: ComponentRTP,
		})
		require.NoError(t, err)

		return local, remote
	}

	local, remote := newPair(1000)
	require.NoError(t, agent.loop.Run(t.Context(), func(context.Context) { agent.addPair(local, remote) }))
	go agent.connectivityChecks()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 20 {
			l, r := newPair(2000 + i)
			_ = agent.loop.Run(t.Context(), func(context.Context) {
				agent.addPair(l, r)
				agent.getSelector().ContactCandidates()
			})
		}
	}()
	for range 20 {
		_ = agent.RenominateCandidate(local, remote)
	}
	<-done
	require.Eventually(t, func() bool {
		return agent.getSelector().PendingNomination().Load() == nil
	}, time.Second, 10*time.Millisecond)
}

func TestAgentRenominateCandidate(t *testing.T) {
	t.Run("controlling agent can renominate from binding request handler", func(t *testing.T) {
		nominationCounter := uint32(0)
		agent, err := NewAgent(WithRenomination(func() uint32 {
			nominationCounter++

			return nominationCounter
		}))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Set up credentials for STUN authentication
		agent.localUfrag = testLocalUfrag
		agent.localPwd = testLocalPwd
		agent.remoteUfrag = testRemoteUfrag
		agent.remotePwd = testRemotePwd

		// Set agent as controlling
		agent.setRole(true)

		// Create test candidates with mock connection
		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		// Mock the connection for the local candidate to avoid nil pointer
		mockConn := &fakenet.MockPacketConn{}
		local.conn = mockConn

		// Add pair to agent
		pair := agent.addPair(local, remote)
		pair.state = CandidatePairStateSucceeded

		// Test renomination
		var handlerErr error
		agent.userBindingRequestHandler = func(_ *stun.Message, local, remote Candidate, _ *CandidatePair) bool {
			handlerErr = agent.RenominateCandidate(local, remote)

			return false
		}
		done := make(chan error, 1)
		go func() {
			done <- agent.loop.Run(t.Context(), func(context.Context) {
				agent.handleBindingRequestWithCustomHandler(nil, local, remote, pair)
			})
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Second):
			require.FailNow(t, "renomination blocked the binding request handler")
		}
		require.NoError(t, handlerErr)
		require.Len(t, agent.forceCandidateContact, 1)
		go agent.connectivityChecks()
		require.Eventually(t, func() bool {
			return agent.getSelector().PendingNomination().Load() == nil
		}, time.Second, 10*time.Millisecond)

		require.NoError(t, agent.loop.Run(t.Context(), func(context.Context) {
			assert.Equal(t, uint32(1), nominationCounter)
			if assert.NotEmpty(t, agent.pendingBindingRequests) {
				assert.Equal(t, uint32(1), *agent.pendingBindingRequests[0].nominationValue)
			}
		}))

		for i, invalidate := range []func(){
			func() { agent.setSelector() },
			func() {
				agent.setRole(false)
				agent.setRole(true)
			},
		} {
			oldSlot := agent.getSelector().PendingNomination()
			require.NoError(t, agent.loop.Run(t.Context(), func(context.Context) {
				invalidate()
				oldSlot.Store(&pendingNomination{local: local, remote: remote})
				assert.NoError(t, agent.RenominateCandidate(local, remote))
			}))
			require.Eventually(t, func() bool {
				return agent.getSelector().PendingNomination().Load() == nil
			}, time.Second, 10*time.Millisecond)
			require.NoError(t, agent.loop.Run(t.Context(), func(context.Context) {
				assert.EqualValues(t, i+2, nominationCounter)
			}))
			require.NotNil(t, oldSlot.Load())
		}
	})

	t.Run("non-controlling agent cannot renominate", func(t *testing.T) {
		agent, local, remote := createRenominationTestAgent(t, false)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		err := agent.RenominateCandidate(local, remote)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "only controlling agent can renominate")
	})

	t.Run("renomination when disabled", func(t *testing.T) {
		config := []AgentOption{}

		agent, err := NewAgent(config...)
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		agent.setRole(true)

		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		err = agent.RenominateCandidate(local, remote)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "renomination is not enabled")
	})

	t.Run("pair fails before queued renomination is sent", func(t *testing.T) {
		agent, local, remote := createRenominationTestAgent(t, true)
		defer func() { require.NoError(t, agent.Close()) }()
		localHost, ok := local.(*CandidateHost)
		require.True(t, ok)
		conn := &mockPacketConnWithCapture{}
		localHost.conn = conn

		require.NoError(t, agent.loop.Run(t.Context(), func(context.Context) {
			pair := agent.addPair(local, remote)
			pair.state = CandidatePairStateSucceeded
			assert.NoError(t, agent.RenominateCandidate(local, remote))
			pair.state = CandidatePairStateFailed

			slot := agent.getSelector().PendingNomination()
			assert.NoError(t, agent.renominateCandidate(slot))
			assert.Nil(t, slot.Load())
			assert.Empty(t, agent.pendingBindingRequests)
			assert.Empty(t, conn.sentPackets)
		}))
	})

	t.Run("renomination with non-existent candidate pair is dropped", func(t *testing.T) {
		agent, local, remote := createRenominationTestAgent(t, true)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		err := agent.RenominateCandidate(local, remote)
		require.NoError(t, err)
		go agent.connectivityChecks()
		require.Eventually(t, func() bool {
			return agent.getSelector().PendingNomination().Load() == nil
		}, time.Second, 10*time.Millisecond)
		require.NoError(t, agent.loop.Run(t.Context(), func(context.Context) {
			assert.Empty(t, agent.pendingBindingRequests)
		}))
	})
}

func TestControllingRenominationResponseOrder(t *testing.T) {
	agent, local, remote := createRenominationTestAgent(t, true)
	defer func() { require.NoError(t, agent.Close()) }()
	localHost, ok := local.(*CandidateHost)
	require.True(t, ok)
	localHost.conn = &mockPacketConnWithCapture{}
	other, err := NewCandidateHost(&CandidateHostConfig{
		Network: "udp", Address: "127.0.0.1", Port: 54322, Component: ComponentRTP,
	})
	require.NoError(t, err)
	first := agent.addPair(local, remote)
	second := agent.addPair(local, other)
	requests := []struct {
		pair  *CandidatePair
		value uint32
	}{
		{first, 1},
		{second, 2},
		{first, 2},
		{first, 3},
	}
	responses := make([]*stun.Message, len(requests))
	for i, request := range requests {
		require.NoError(t, agent.sendNominationRequest(request.pair, request.value))
		responses[i] = &stun.Message{TransactionID: agent.pendingBindingRequests[i].transactionID}
	}

	// A newer response wins; delayed lower and equal values must not undo it.
	for _, i := range []int{1, 0, 2, 3} {
		pair := requests[i].pair
		agent.getSelector().HandleSuccessResponse(responses[i], pair.Local, pair.Remote, pair.Remote.addrPort())
		if i == 3 {
			require.Same(t, first, agent.getSelectedPair())
		} else {
			require.Same(t, second, agent.getSelectedPair())
		}
	}
}

func TestSendNominationRequest(t *testing.T) {
	t.Run("STUN message contains nomination attribute", func(t *testing.T) {
		nominationCounter := uint32(0)
		agent, err := NewAgent(WithRenomination(func() uint32 {
			nominationCounter++

			return nominationCounter
		}))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Set up credentials for STUN authentication
		agent.localUfrag = testLocalUfrag
		agent.localPwd = testLocalPwd
		agent.remoteUfrag = testRemoteUfrag
		agent.remotePwd = testRemotePwd

		agent.isControlling.Store(true)

		// Create test candidates
		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		// Mock connection to capture sent messages
		mockConn := &mockPacketConnWithCapture{}
		local.conn = mockConn

		pair := agent.addPair(local, remote)
		pair.state = CandidatePairStateSucceeded

		// Test sendNominationRequest directly
		nominationValue := uint32(123)
		err = agent.sendNominationRequest(pair, nominationValue)
		assert.NoError(t, err)

		// Verify message was sent
		assert.True(t, len(mockConn.sentPackets) > 0)

		// Parse the sent STUN message
		msg := &stun.Message{}
		err = msg.UnmarshalBinary(mockConn.sentPackets[0])
		assert.NoError(t, err)

		// Verify it's a binding request
		assert.True(t, msg.Type.Method == stun.MethodBinding)
		assert.True(t, msg.Type.Class == stun.ClassRequest)

		// Verify USE-CANDIDATE is present
		assert.True(t, msg.Contains(stun.AttrUseCandidate))

		// Verify nomination attribute is present
		var nomination NominationAttribute
		err = nomination.GetFrom(msg)
		assert.NoError(t, err)
		assert.Equal(t, nominationValue, nomination.Value)

		attributeIndexes := make(map[stun.AttrType]int)
		for i, attr := range msg.Attributes {
			attributeIndexes[attr.Type] = i
		}
		nominationIndex, hasNomination := attributeIndexes[agent.nominationAttribute]
		integrityIndex, hasIntegrity := attributeIndexes[stun.AttrMessageIntegrity]
		fingerprintIndex, hasFingerprint := attributeIndexes[stun.AttrFingerprint]
		assert.True(t, hasNomination)
		assert.True(t, hasIntegrity)
		assert.True(t, hasFingerprint)
		assert.Less(t, nominationIndex, integrityIndex)
		assert.Less(t, integrityIndex, fingerprintIndex)
	})

	t.Run("STUN message without nomination when disabled", func(t *testing.T) {
		config := []AgentOption{}

		agent, err := NewAgent(config...)
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Set up credentials
		agent.localUfrag = testLocalUfrag
		agent.localPwd = testLocalPwd
		agent.remoteUfrag = testRemoteUfrag
		agent.remotePwd = testRemotePwd

		agent.isControlling.Store(true)

		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		mockConn := &mockPacketConnWithCapture{}
		local.conn = mockConn

		pair := agent.addPair(local, remote)

		// Send nomination with value 0 (should not include nomination attribute)
		err = agent.sendNominationRequest(pair, 0)
		assert.NoError(t, err)

		// Parse the sent message
		msg := &stun.Message{}
		err = msg.UnmarshalBinary(mockConn.sentPackets[0])
		assert.NoError(t, err)

		// Verify USE-CANDIDATE is present
		assert.True(t, msg.Contains(stun.AttrUseCandidate))

		// Verify nomination attribute is NOT present
		var nomination NominationAttribute
		err = nomination.GetFrom(msg)
		assert.Error(t, err) // Should fail since attribute is not present
	})
}

func TestRenominationErrorCases(t *testing.T) {
	t.Run("getNominationValue with nil generator", func(t *testing.T) {
		// Try to create agent with nil generator - should fail
		_, err := NewAgent(WithRenomination(nil))
		assert.ErrorIs(t, err, ErrInvalidNominationValueGenerator)

		// Create agent without renomination for testing
		agent, err := NewAgent()
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Should return 0 when no generator is set
		value := agent.getNominationValue()
		assert.Equal(t, uint32(0), value)
	})

	t.Run("STUN message build with invalid attributes", func(t *testing.T) {
		agent, err := NewAgent(WithRenomination(func() uint32 { return 1 }))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Set up minimal credentials but missing remote password
		agent.localUfrag = "localufrag"
		agent.localPwd = "localpwd"
		agent.remoteUfrag = "remoteufrag"
		// agent.remotePwd = "" // Missing remote password

		agent.isControlling.Store(true)

		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		mockConn := &mockPacketConnWithCapture{}
		local.conn = mockConn

		pair := agent.addPair(local, remote)

		// This should succeed even with missing remote password
		// as the STUN library will still build the message
		err = agent.sendNominationRequest(pair, 1)
		assert.NoError(t, err)
	})
}

func TestNominationValueBoundaries(t *testing.T) {
	t.Run("24-bit maximum value", func(t *testing.T) {
		maxValue := uint32((1 << 24) - 1) // 0xFFFFFF
		attr := NominationAttribute{Value: maxValue}

		m := &stun.Message{}
		err := attr.AddTo(m)
		assert.NoError(t, err)

		var parsed NominationAttribute
		err = parsed.GetFrom(m)
		assert.NoError(t, err)
		assert.Equal(t, maxValue, parsed.Value)
	})

	t.Run("zero nomination value", func(t *testing.T) {
		attr := NominationAttribute{Value: 0}

		m := &stun.Message{}
		err := attr.AddTo(m)
		assert.NoError(t, err)

		var parsed NominationAttribute
		err = parsed.GetFrom(m)
		assert.NoError(t, err)
		assert.Equal(t, uint32(0), parsed.Value)
	})

	t.Run("nomination value overflow", func(t *testing.T) {
		// Test value larger than 24-bit
		overflowValue := uint32(1 << 25) // Larger than 24-bit max
		attr := NominationAttribute{Value: overflowValue}

		m := &stun.Message{}
		err := attr.AddTo(m)
		assert.NoError(t, err)

		var parsed NominationAttribute
		err = parsed.GetFrom(m)
		assert.NoError(t, err)

		// Should be truncated to 24-bit value
		expectedValue := overflowValue & 0xFFFFFF
		assert.Equal(t, expectedValue, parsed.Value)
	})

	t.Run("invalid attribute size", func(t *testing.T) {
		m := &stun.Message{}
		// Add a nomination attribute with invalid size (too short)
		m.Add(DefaultNominationAttribute, []byte{0x01, 0x02}) // Only 2 bytes instead of 4

		var nomination NominationAttribute
		err := nomination.GetFrom(m)
		assert.Error(t, err)
		assert.Equal(t, stun.ErrAttributeSizeInvalid, err)
	})

	t.Run("configurable nomination attribute type", func(t *testing.T) {
		// Test with custom attribute type
		customAttrType := stun.AttrType(0x0040)
		attr := NominationAttribute{Value: 12345}

		m := &stun.Message{}
		err := attr.AddToWithType(m, customAttrType)
		assert.NoError(t, err)

		// Try to read with default type - should fail
		var parsed1 NominationAttribute
		err = parsed1.GetFrom(m)
		assert.Error(t, err)

		// Read with custom type - should succeed
		var parsed2 NominationAttribute
		err = parsed2.GetFromWithType(m, customAttrType)
		assert.NoError(t, err)
		assert.Equal(t, uint32(12345), parsed2.Value)
	})

	t.Run("NominationSetter with custom attribute type", func(t *testing.T) {
		customAttrType := stun.AttrType(0x0050)
		setter := NominationSetter{Value: 98765, AttrType: customAttrType}

		m := &stun.Message{}
		err := setter.AddTo(m)
		assert.NoError(t, err)

		// Verify the attribute was added with custom type
		var parsed NominationAttribute
		err = parsed.GetFromWithType(m, customAttrType)
		assert.NoError(t, err)
		assert.Equal(t, uint32(98765), parsed.Value)

		// Verify it wasn't added with default type
		var parsedDefault NominationAttribute
		err = parsedDefault.GetFrom(m)
		assert.Error(t, err)
	})
}

func TestControlledSelectorWithActualSTUNMessages(t *testing.T) {
	t.Run("HandleBindingRequest with nomination attribute", func(t *testing.T) {
		agent, err := NewAgent(WithRenomination(DefaultNominationValueGenerator()))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Set up credentials for STUN
		agent.localUfrag = testLocalUfrag
		agent.localPwd = testLocalPwd
		agent.remoteUfrag = testRemoteUfrag
		agent.remotePwd = testRemotePwd

		selector := &controlledSelector{agent: agent, log: agent.log}
		selector.Start()

		// Create test candidates
		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		// Mock connection for response
		mockConn := &mockPacketConnWithCapture{}
		local.conn = mockConn

		// Create STUN binding request with nomination and USE-CANDIDATE
		msg, err := stun.Build(
			stun.BindingRequest,
			stun.TransactionID,
			stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag),
			UseCandidate(),
			Nomination(5), // First nomination value
			stun.NewShortTermIntegrity(agent.localPwd),
			stun.Fingerprint,
		)
		assert.NoError(t, err)

		// Handle the binding request
		selector.HandleBindingRequest(msg, local, remote)

		// Verify selector accepted the nomination
		assert.NotNil(t, selector.lastNomination)
		assert.Equal(t, uint32(5), *selector.lastNomination)

		// Create another STUN request with higher nomination value
		msg2, err := stun.Build(
			stun.BindingRequest,
			stun.TransactionID,
			stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag),
			UseCandidate(),
			Nomination(10), // Higher nomination value
			stun.NewShortTermIntegrity(agent.localPwd),
			stun.Fingerprint,
		)
		assert.NoError(t, err)

		// Handle the second binding request
		selector.HandleBindingRequest(msg2, local, remote)

		// Should accept higher nomination
		assert.Equal(t, uint32(10), *selector.lastNomination)

		// Create another STUN request with lower nomination value
		msg3, err := stun.Build(
			stun.BindingRequest,
			stun.TransactionID,
			stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag),
			UseCandidate(),
			Nomination(7), // Lower nomination value
			stun.NewShortTermIntegrity(agent.localPwd),
			stun.Fingerprint,
		)
		assert.NoError(t, err)

		// Handle the third binding request
		selector.HandleBindingRequest(msg3, local, remote)

		// Should reject lower nomination (lastNomination should remain 10)
		assert.Equal(t, uint32(10), *selector.lastNomination)
	})

	t.Run("HandleBindingRequest without nomination attribute", func(t *testing.T) {
		agent, err := NewAgent(WithRenomination(DefaultNominationValueGenerator()))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		agent.localUfrag = testLocalUfrag
		agent.localPwd = testLocalPwd
		agent.remoteUfrag = testRemoteUfrag
		agent.remotePwd = testRemotePwd

		selector := &controlledSelector{agent: agent, log: agent.log}
		selector.Start()

		local, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 12345, Component: 1})
		assert.NoError(t, err)

		remote, err := NewCandidateHost(&CandidateHostConfig{Network: "udp", Address: "127.0.0.1", Port: 54321, Component: 1})
		assert.NoError(t, err)

		mockConn := &mockPacketConnWithCapture{}
		local.conn = mockConn

		// Create STUN binding request without nomination (standard ICE)
		msg, err := stun.Build(
			stun.BindingRequest,
			stun.TransactionID,
			stun.NewUsername(agent.localUfrag+":"+agent.remoteUfrag),
			UseCandidate(),
			// No nomination attribute
			stun.NewShortTermIntegrity(agent.localPwd),
			stun.Fingerprint,
		)
		assert.NoError(t, err)

		// Handle the binding request
		selector.HandleBindingRequest(msg, local, remote)

		// Without nomination attribute, lastNomination should remain nil
		assert.Nil(t, selector.lastNomination)
	})
}

func TestInvalidRenominationConfig(t *testing.T) {
	t.Run("nil nomination generator with renomination enabled", func(t *testing.T) {
		config := []AgentOption{}

		// Without renomination, agent should work fine
		agent, err := NewAgent(config...)
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent.Close())
		}()

		// Agent should be created successfully without renomination
		assert.False(t, agent.enableRenomination)
		assert.Nil(t, agent.nominationValueGenerator)

		// getNominationValue should return 0
		value := agent.getNominationValue()
		assert.Equal(t, uint32(0), value)
	})

	t.Run("different generator behaviors", func(t *testing.T) {
		// Test constant generator
		agent1, err := NewAgent(WithRenomination(func() uint32 { return 42 }))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent1.Close())
		}()

		value1 := agent1.getNominationValue()
		value2 := agent1.getNominationValue()
		assert.Equal(t, uint32(42), value1)
		assert.Equal(t, uint32(42), value2)

		// Test incrementing generator
		counter := uint32(0)
		agent2, err := NewAgent(WithRenomination(func() uint32 {
			counter++

			return counter
		}))
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, agent2.Close())
		}()

		value3 := agent2.getNominationValue()
		value4 := agent2.getNominationValue()
		assert.Equal(t, uint32(1), value3)
		assert.Equal(t, uint32(2), value4)
	})

	t.Run("controlled agent handles renomination regardless of local config", func(t *testing.T) {
		// Create controlled agent with renomination DISABLED
		controlledAgent, err := NewAgent()
		assert.NoError(t, err)
		defer func() {
			assert.NoError(t, controlledAgent.Close())
		}()

		// Set up as controlled (non-controlling)
		controlledAgent.isControlling.Store(false)

		// Create controlled selector to test nomination handling
		selector := &controlledSelector{agent: controlledAgent, log: controlledAgent.log}

		// Test 1: Should accept nomination without value (standard ICE)
		assert.True(t, selector.shouldAcceptNomination(nil))

		// Test 2: Should accept first nomination with value (renomination from controlling side)
		value1 := uint32(1)
		assert.True(t, selector.shouldAcceptNomination(&value1))
		assert.Equal(t, &value1, selector.lastNomination)

		// Test 3: Should accept higher nomination value
		value2 := uint32(2)
		assert.True(t, selector.shouldAcceptNomination(&value2))
		assert.Equal(t, &value2, selector.lastNomination)

		// Test 4: Should reject lower nomination value
		value0 := uint32(0)
		assert.False(t, selector.shouldAcceptNomination(&value0))
		assert.Equal(t, &value2, selector.lastNomination) // Should remain unchanged
	})
}

func TestAgentWithCustomNominationAttribute(t *testing.T) {
	t.Run("agent uses custom nomination attribute with option", func(t *testing.T) {
		customAttr := uint16(0x0042)

		// Create agent with custom nomination attribute using option
		agent, err := NewAgent(
			WithRenomination(func() uint32 { return 100 }),
			WithNominationAttribute(customAttr),
		)
		assert.NoError(t, err)
		defer agent.Close() //nolint:errcheck

		// Verify the agent has the custom attribute configured
		assert.Equal(t, stun.AttrType(customAttr), agent.nominationAttribute)
	})

	t.Run("agent uses default nomination attribute when not configured", func(t *testing.T) {
		agentConfig := []AgentOption{}

		agent, err := NewAgent(agentConfig...)
		assert.NoError(t, err)
		defer agent.Close() //nolint:errcheck

		// Verify the agent has the default attribute
		assert.Equal(t, stun.AttrType(0xC001), agent.nominationAttribute)
	})

	t.Run("multiple options can be applied", func(t *testing.T) {
		customAttr := uint16(0x0055)

		// Test that multiple options can be applied
		agent, err := NewAgent(
			WithRenomination(func() uint32 { return 200 }),
			WithNominationAttribute(customAttr),
		)
		assert.NoError(t, err)
		defer agent.Close() //nolint:errcheck

		assert.Equal(t, stun.AttrType(customAttr), agent.nominationAttribute)
	})

	t.Run("WithNominationAttribute returns error for invalid value", func(t *testing.T) {
		// Test that 0x0000 is rejected as invalid
		_, err := NewAgent(WithNominationAttribute(0x0000))
		assert.ErrorIs(t, err, ErrInvalidNominationAttribute)
	})
}

func TestRenominateAliasCandidate(t *testing.T) {
	t.Cleanup(test.CheckRoutines(t))
	muxNet, peerNet, stop := newUDPMuxTestVNet(t, udpMuxTestIP1)
	t.Cleanup(stop)
	server := newAliasTestAgent(t, WithNet(muxNet), WithUDPMux(newAliasTestUDPMux(t, muxNet, udpMuxTestIP1)),
		hostAppendRule(udpMuxTestIP1, "192.0.2.4"), WithRenomination(DefaultNominationValueGenerator()))
	client := newAliasTestAgent(t, WithNet(peerNet))
	gatherAndExchangeCandidates(t, server, client, hostGatherOptions(NetworkTypeUDP4), hostGatherOptions(NetworkTypeUDP4))
	connectGathered(t, client, server)

	locals, err := server.GetLocalCandidates()
	require.NoError(t, err)
	require.Len(t, locals, 2)
	remotes, err := server.GetRemoteCandidates()
	require.NoError(t, err)
	require.NotEmpty(t, remotes)

	lastNomination := func(agent *Agent) (value uint32) {
		require.NoError(t, agent.loop.Run(agent.loop, func(context.Context) {
			var last *uint32
			switch selector := agent.getSelector().(type) {
			case *controllingSelector:
				last = selector.lastNomination
			case *controlledSelector:
				last = selector.lastNomination
			}
			if last != nil {
				value = *last
			}
		}))

		return value
	}
	for _, local := range locals {
		previous := lastNomination(server)
		require.NoError(t, server.RenominateCandidate(local, remotes[0]))
		// The controlling side records the nomination once the peer has accepted it.
		require.Eventually(t, func() bool { return lastNomination(server) > previous }, 5*time.Second, 10*time.Millisecond,
			"nomination of %s did not complete", local)
		require.Equal(t, lastNomination(server), lastNomination(client))

		selected, err := server.GetSelectedCandidatePair()
		require.NoError(t, err)
		require.Equal(t, udpMuxTestIP1, selected.Local.Address(), "the owner stays selected")
	}
}
