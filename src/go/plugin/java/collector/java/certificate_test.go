// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"crypto/x509"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestIdentityIgnoresTheClock(t *testing.T) {
	identity, err := newIdentity()
	require.NoError(t, err)
	pair, err := identity.keyPair()
	require.NoError(t, err)
	trusted := x509.NewCertPool()
	trusted.AddCert(pair.Leaf)
	now := time.Now()
	for name, clock := range map[string]time.Time{
		"never set":     time.Unix(0, 0),
		"set back":      now.AddDate(-1, 0, 0),
		"correct":       now,
		"set far ahead": now.AddDate(100, 0, 0),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := pair.Leaf.Verify(x509.VerifyOptions{
				CurrentTime: clock,
				DNSName:     protocol.ReceiverHost,
				Roots:       trusted,
			})
			require.NoError(t, err)
		})
	}
}
