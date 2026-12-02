// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// sdkSink writes one stream through the journal SDK: eager open, strict identity, compact, uncompressed, unsealed.
type sdkSink struct {
	mu                  sync.Mutex
	log                 *sdkjournal.Log
	host                Host
	binaryEncodedFields atomic.Uint64
}

func openSDKSink(dir, source string, policy Policy, host Host) (*sdkSink, error) {
	if host == nil {
		return nil, errors.New("missing journal host provider")
	}

	logCfg := sdkjournal.LogConfig{
		Source: source,
		Options: sdkjournal.Options{
			MachineID:   host.MachineID(),
			BootID:      host.BootID(),
			Compact:     true,
			Compression: sdkjournal.CompressionNone,
			Seal:        nil,
		},
		RotationPolicy:  rotationPolicy(policy),
		RetentionPolicy: retentionPolicy(policy),
		OpenMode:        sdkjournal.LogOpenEager,
		IdentityMode:    sdkjournal.LogIdentityStrict,
	}

	log, err := sdkjournal.NewLog(dir, logCfg)
	if err != nil {
		return nil, fmt.Errorf("open journal log %s: %w", dir, err)
	}

	return &sdkSink{
		log:  log,
		host: host,
	}, nil
}

func rotationPolicy(p Policy) sdkjournal.RotationPolicy {
	policy := sdkjournal.RotationPolicy{}
	if p.RotationSize > 0 {
		policy = policy.WithMaxFileSize(p.RotationSize)
	}
	if p.RotationDuration > 0 {
		policy = policy.WithMaxDuration(p.RotationDuration)
	}
	return policy
}

func retentionPolicy(p Policy) sdkjournal.RetentionPolicy {
	policy := sdkjournal.RetentionPolicy{}
	if p.MaxSize > 0 {
		policy = policy.WithMaxBytes(p.MaxSize)
	}
	if p.MaxDuration > 0 {
		policy = policy.WithMaxAge(p.MaxDuration)
	}
	return policy
}

func (s *sdkSink) writeRaw(payloads [][]byte, binaryFields int, realtimeUsec, monotonicUsec int64) error {
	if realtimeUsec < 0 || monotonicUsec < 0 {
		return errNegativeTimestamp
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return sdkjournal.ErrWriterClosed
	}
	err := s.log.AppendRaw(payloads, sdkjournal.EntryOptions{
		RealtimeUsec:     uint64(realtimeUsec),
		RealtimeUsecSet:  true,
		MonotonicUsec:    uint64(monotonicUsec),
		MonotonicUsecSet: true,
		BootID:           s.host.BootID(),
	})
	if err != nil {
		return err
	}
	if binaryFields > 0 {
		s.binaryEncodedFields.Add(uint64(binaryFields))
	}
	return nil
}

func (s *sdkSink) binaryFieldCount() uint64 {
	return s.binaryEncodedFields.Load()
}

func (s *sdkSink) sweepRetention() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return sdkjournal.ErrWriterClosed
	}
	return s.log.EnforceRetention()
}

func (s *sdkSink) sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return sdkjournal.ErrWriterClosed
	}
	return s.log.Sync()
}

func (s *sdkSink) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.log == nil {
		return nil
	}
	err := s.log.Close()
	s.log = nil
	return err
}
