// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package ice

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"github.com/pion/ice/v5/internal/fakenet"
	"github.com/pion/stun/v5"
	"github.com/stretchr/testify/require"
)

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
