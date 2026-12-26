// SPDX-License-Identifier: GPL-3.0-or-later

package java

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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/net/netutil"
)

func (c *Collector) run(ctx context.Context, ready func()) error {
	if c.isTerminal() {
		return errors.New("interactive Java attachment is disabled")
	}
	if !c.LiveInstrumentation {
		ready()
		<-ctx.Done()
		return nil
	}
	if ctx.Err() != nil {
		return nil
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
	if _, err := c.reconcile(j, nil, ""); err != nil {
		return err
	}
	for _, a := range j.state.Attempts {
		c.admit(a)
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
	var pending []protocol.Process
	var active string

	for {
		select {
		case <-parent.Done():
			return nil
		case err := <-serveErr:
			return err
		case <-nextScan.C:
			if ctx.Err() == nil {
				scan()
			}
		case report := <-scans:
			nextScan.Reset(c.scanInterval)
			if report.err != nil {
				pending = nil
				c.markDiscoveryUnavailable()
				continue
			}
			var err error
			pending, err = c.reconcile(j, report.processes, active)
			if err != nil {
				return err
			}
		case result := <-results:
			if err := c.acknowledge(j, active, result); err != nil {
				return err
			}
			active = ""
		}
		if active != "" || len(pending) == 0 || ctx.Err() != nil {
			continue
		}
		req, err := c.dispatch(ctx, j, pending)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if req == nil {
			pending = nil
			continue
		}
		active = req.Instance()
		workers.Go(func() { results <- c.helper.attach(ctx, *req) })
	}
}
