// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"crypto/sha256"
)

// admission is the identity that the exports sent with a token must carry.
type admission struct {
	instance    string
	application string
}

type tokenHash [sha256.Size]byte

func hashToken(token string) tokenHash { return sha256.Sum256([]byte(token)) }

// admit accepts exports from a JVM that is about to load the agent.
func (c *Collector) admit(a attempt) { c.grant(a, c.ingress.Admit) }

// restore accepts exports from a JVM that may already run the agent. Repeating
// it leaves the producer's current export stream intact.
func (c *Collector) restore(a attempt) { c.grant(a, c.ingress.Restore) }

func (c *Collector) grant(a attempt, admitProducer func(instance, application string)) {
	if !a.mayBeLoaded() || a.Process.PriorLoad || !c.allows(a.Process.UID) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	instance, application := a.Process.Instance(), a.Process.Application
	c.credentials[hashToken(a.Token)] = admission{
		instance:    instance,
		application: application,
	}
	admitProducer(instance, application)
}

// revoke refuses further exports and forgets what the producer has reported.
func (c *Collector) revoke(instance string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for hash, admitted := range c.credentials {
		if admitted.instance == instance {
			delete(c.credentials, hash)
		}
	}
	c.ingress.Remove(instance)
	delete(c.metrics.observed, instance)
}

// release revokes every producer and clears the displayed state when the job stops.
func (c *Collector) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, admitted := range c.credentials {
		c.ingress.Remove(admitted.instance)
	}
	clear(c.credentials)
	clear(c.metrics.observed)
	clear(c.targets)
}
