// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
	"golang.org/x/net/netutil"
)

func (c *Collector) run(ctx context.Context, ready func()) error {
	if c.isTerminal() {
		return errors.New("interactive Java attachment is disabled")
	}
	if _, err := c.policy(); err != nil {
		return err
	}
	boot, err := os.ReadFile(filepath.Join(c.runtime.ProcDir, "sys/kernel/random/boot_id"))
	if err != nil {
		return err
	}
	bootID := strings.TrimSpace(string(boot))
	if bootID == "" {
		return errors.New("empty Linux boot identity")
	}
	j, err := openJournal(c.runtime.StateDir, bootID)
	if err != nil {
		return err
	}
	defer j.close()
	pair, err := j.state.Receiver.keyPair()
	if err != nil {
		return err
	}
	listener, err := c.listen("tcp4", fmt.Sprintf("127.0.0.1:%d", j.state.Port))
	if err != nil {
		return fmt.Errorf("bind persisted Java receiver: %w", err)
	}
	defer listener.Close()
	// An existing producer can reconnect immediately. Restore ownership
	// before serving even if the first privileged scan fails or stalls.
	policy, err := c.policy()
	if err != nil {
		return err
	}
	if _, err := c.reconcile(j, nil, policy, ""); err != nil {
		return err
	}
	for _, a := range j.state.Attempts {
		if policy.Allows(a.Process.UID) {
			c.admit(a)
		}
	}
	server := c.receiverServer()
	tlsListener := tls.NewListener(netutil.LimitListener(listener, 16), &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pair},
	})
	serveErr := make(chan error, 1)
	var serving sync.WaitGroup
	serving.Go(func() { serveErr <- server.Serve(tlsListener) })
	defer func() {
		_ = server.Close()
		serving.Wait()
		c.mu.Lock()
		for _, a := range c.credentials {
			c.ingress.Remove(a.instance)
		}
		clear(c.credentials)
		clear(c.metrics.observed)
		clear(c.targets)
		c.mu.Unlock()
	}()
	ready()
	return c.monitor(ctx, j, serveErr)
}

type scanResult struct {
	processes []protocol.Process
	err       error
}

// Slow JVM activation must never block status, exports or the next discovery.
// The latest scan replaces the queue, while the journal serializes attempts.
func (c *Collector) monitor(parent context.Context, j *journal, serveErr <-chan error) error {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	scans := make(chan scanResult, 1)
	results := make(chan protocol.AttachResult, 1)
	scan := func() {
		workers.Go(func() {
			ps, err := c.helper.discover(ctx)
			scans <- scanResult{ps, err}
		})
	}
	nextScan := time.NewTimer(0)
	defer nextScan.Stop()
	guard := time.NewTicker(time.Second)
	defer guard.Stop()
	var pending []protocol.Process
	var active string
	var cancelLoad context.CancelFunc
	for {
		select {
		case <-parent.Done():
			return nil
		case err := <-serveErr:
			return err
		case <-guard.C:
			policy, err := c.policy()
			if err != nil {
				return err
			}
			for key, a := range j.state.Attempts {
				if !policy.Allows(a.Process.UID) {
					c.revoke(key)
					if key == active {
						cancelLoad()
					}
				}
			}
		case <-nextScan.C:
			if _, err := c.policy(); err != nil {
				return err
			}
			scan()
		case report := <-scans:
			nextScan.Reset(c.scanInterval)
			if report.err != nil {
				pending = nil
				c.markDiscoveryUnavailable()
				continue
			}
			policy, err := c.policy()
			if err != nil {
				return err
			}
			pending, err = c.reconcile(j, report.processes, policy, active)
			if err != nil {
				return err
			}
		case result := <-results:
			cancelLoad()
			if err := c.acknowledge(j, active, result); err != nil {
				return err
			}
			active = ""
		}
		if active != "" || len(pending) == 0 || ctx.Err() != nil {
			continue
		}
		req, err := c.dispatch(ctx, j, pending)
		if err != nil {
			return err
		}
		if req == nil {
			pending = nil
			continue
		}
		active = req.Instance()
		task, stop := context.WithCancel(ctx)
		cancelLoad = stop
		workers.Go(func() { results <- c.helper.attach(task, *req) })
	}
}
