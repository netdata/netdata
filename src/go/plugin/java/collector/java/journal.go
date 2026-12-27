// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	stateFileName = "state.json"
	maxStateSize  = 1 << 20

	// maxAttempts bounds the attachments recorded in one boot.
	maxAttempts = 256
)

// attempt records a JVM that the helper was asked to attach to, or whose boot
// marker shows that it may have been loaded earlier. It is saved before the
// helper contacts the JVM, so an attachment is never repeated.
type attempt struct {
	Process protocol.Process `json:"process"`
	Token   string           `json:"token"`
	Status  string           `json:"status"`
	Detail  string           `json:"detail"`
}

// mayBeLoaded holds until the helper confirms a refusal. A missing answer never
// proves that the JVM is unchanged.
func (a attempt) mayBeLoaded() bool { return a.Status != protocol.Blocked }

type persistentState struct {
	Receiver receiverIdentity   `json:"receiver"`
	Version  int                `json:"version"`
	BootID   string             `json:"boot_id"`
	Port     uint16             `json:"port"`
	Attempts map[string]attempt `json:"attempts"`
}

// journal is the state of this boot, owned by one running job.
type journal struct {
	dir   string
	lock  *filelock.Locker
	state persistentState
}

func openJournal(dir, bootID string) (*journal, error) {
	if err := ensureStateDir(dir); err != nil {
		return nil, err
	}
	j := &journal{
		dir:  dir,
		lock: filelock.New(dir),
	}
	locked, err := j.lock.Lock("java")
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("another java.plugin owns the attachment state")
	}
	if err := j.load(bootID); err != nil {
		j.close()
		return nil, err
	}
	return j, nil
}

// load continues the state of this boot or starts a new one. No JVM outlives a
// reboot, so earlier attempts and credentials are obsolete.
func (j *journal) load(bootID string) error {
	saved, err := readJournal(j.dir, bootID)
	if err != nil {
		return err
	}
	if saved.BootID == bootID {
		j.state = saved
		return nil
	}
	identity, err := newIdentity()
	if err != nil {
		return err
	}
	j.state = persistentState{
		Version:  protocol.Version,
		BootID:   bootID,
		Port:     protocol.ReceiverPort,
		Receiver: identity,
		Attempts: make(map[string]attempt),
	}
	return j.save()
}

// ensureStateDir creates a private directory. The state holds credentials, so an
// existing directory that others can access is refused, not repaired.
func ensureStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !isPrivate(info) {
		return errors.New("private Java state directory required")
	}
	// Sync the parent even when another candidate created this directory. The
	// Agent's state directory may be a symlink, which SyncDir does not follow.
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return err
	}
	return safefile.SyncDir(parent)
}

func isPrivate(info os.FileInfo) bool { return info.Mode().Perm()&0077 == 0 }

// readJournal returns the state saved in this boot, or an empty one. An earlier
// boot's state is obsolete and another version of the plugin may have written it,
// so it is never validated.
func readJournal(dir, bootID string) (persistentState, error) {
	var s persistentState
	path := filepath.Join(dir, stateFileName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if !info.Mode().IsRegular() || !isPrivate(info) {
		return s, errors.New("invalid Java attachment state file")
	}
	data, err := safefile.ReadNoFollow(path, maxStateSize)
	if err != nil {
		return s, fmt.Errorf("invalid Java attachment state file: %w", err)
	}
	// Every version of the plugin must keep these two fields.
	var origin struct {
		BootID  string `json:"boot_id"`
		Version int    `json:"version"`
	}
	if json.Unmarshal(data, &origin) != nil || origin.BootID == "" {
		return s, errors.New("cannot decode Java attachment state")
	}
	if origin.BootID != bootID {
		return s, nil
	}
	if origin.Version != protocol.Version {
		return s, errors.New("Java attachment state of this boot was saved by another version of the plugin")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&s) != nil {
		return persistentState{}, errors.New("cannot decode Java attachment state")
	}
	return s, s.validate()
}

func (s persistentState) validate() error {
	if s.Version != protocol.Version || s.BootID == "" || s.Port != protocol.ReceiverPort || s.Attempts == nil {
		return errors.New("invalid Java attachment state")
	}
	if _, err := s.Receiver.keyPair(); err != nil {
		return err
	}
	// Import boot-local evidence even when dispatch has exhausted its
	// budget. Such records never carry credentials.
	priorLoads := 0
	tokens := make(map[string]bool)
	for instance, a := range s.Attempts {
		if instance != a.Process.Instance() || a.Process.BootID != s.BootID {
			return errors.New("invalid Java attachment identity")
		}
		if err := a.validate(); err != nil {
			return err
		}
		if a.Process.PriorLoad {
			priorLoads++
			continue
		}
		if tokens[a.Token] || len(tokens) >= maxAttempts {
			return errors.New("invalid Java attachment identity or credential")
		}
		tokens[a.Token] = true
	}
	if priorLoads > protocol.MaxProcesses {
		return errors.New("invalid Java load history")
	}
	return nil
}

func (a attempt) validate() error {
	p := a.Process
	switch {
	case p.Application == "" || p.PID <= 0 || p.StartTime == 0:
		return errors.New("invalid Java attachment identity")
	case p.PriorLoad:
		if a.Token != "" || a.Status != protocol.Unknown {
			return errors.New("invalid Java load history")
		}
	case !protocol.ValidToken(a.Token) || p.UID == 0 || p.GID == 0 || !p.Eligible:
		return errors.New("invalid Java attachment identity or credential")
	case !protocol.ValidOutcome(a.Status):
		return errors.New("invalid Java attachment outcome")
	}
	return nil
}

func (j *journal) save() error {
	if err := j.state.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(j.state)
	if err != nil {
		return err
	}
	if len(data) >= maxStateSize {
		return errors.New("Java attachment state exceeds 1 MiB")
	}
	if err := safefile.Replace(filepath.Join(j.dir, stateFileName), data, safefile.Mode{
		Perm: 0600,
	}); err != nil {
		return err
	}
	return safefile.SyncDir(j.dir)
}

func (j *journal) close() { j.lock.UnlockAll() }

func newToken() (string, error) {
	b := make([]byte, protocol.TokenSize)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
