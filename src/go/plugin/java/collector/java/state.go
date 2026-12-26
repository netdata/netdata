// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

type attempt struct {
	Process protocol.Process `json:"process"`
	Token   string           `json:"token"`
	Status  string           `json:"status"`
	Detail  string           `json:"detail"`
}

type persistentState struct {
	Receiver receiverIdentity   `json:"receiver"`
	Version  int                `json:"version"`
	BootID   string             `json:"boot_id"`
	Port     uint16             `json:"port"`
	Attempts map[string]attempt `json:"attempts"`
}

type journal struct {
	dir   string
	lock  *filelock.Locker
	state persistentState
}

func openJournal(dir, bootID string) (*journal, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("private Java state directory required")
	}
	// Sync the parent even when another candidate created this directory.
	if err := syncDirectory(filepath.Dir(dir)); err != nil {
		return nil, err
	}
	j := &journal{dir: dir, lock: filelock.New(dir)}
	locked, err := j.lock.Lock("java")
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("another java.plugin owns the attachment state")
	}
	ok := false
	defer func() {
		if !ok {
			j.close()
		}
	}()
	previous, err := readJournal(dir)
	if err != nil {
		return nil, err
	}
	j.state = previous
	if j.state.BootID != bootID {
		identity, err := newIdentity(time.Now())
		if err != nil {
			return nil, err
		}
		j.state = persistentState{Version: protocol.Version, BootID: bootID, Port: protocol.Port, Receiver: identity, Attempts: make(map[string]attempt)}
		if err := j.save(); err != nil {
			return nil, err
		}
	}
	ok = true
	return j, nil
}

func readJournal(dir string) (persistentState, error) {
	var s persistentState
	f, err := os.Open(filepath.Join(dir, "state.json"))
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return s, fmt.Errorf("invalid Java attachment state file")
	}
	decoder := json.NewDecoder(f)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&s) != nil || decoder.Decode(new(any)) != io.EOF {
		return s, fmt.Errorf("cannot decode Java attachment state")
	}
	return s, s.validate()
}

// ResidualPIDs is available after withdrawal, without acquiring the job,
// binding the port, running discovery, or opening an Attach connection.
func ResidualPIDs(dir string) ([]int, error) {
	s, err := readJournal(dir)
	if err != nil {
		return nil, err
	}
	var pids []int
	if len(s.Attempts) > 0 {
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return nil, err
		}
		if s.BootID == strings.TrimSpace(string(boot)) {
			for _, a := range s.Attempts {
				if a.Status != protocol.Blocked && !processGone("/proc", a.Process) {
					pids = append(pids, a.Process.PID)
				}
			}
		}
	}
	sort.Ints(pids)
	return pids, nil
}

func (s persistentState) validate() error {
	if s.Version != protocol.Version || s.BootID == "" || s.Port != protocol.Port || s.Attempts == nil {
		return fmt.Errorf("invalid Java attachment state")
	}
	if _, err := s.Receiver.keyPair(); err != nil {
		return err
	}
	// Import boot-local evidence even when dispatch has exhausted its
	// budget. Such records never carry credentials.
	var markers int
	tokens := make(map[string]bool)
	for key, a := range s.Attempts {
		p := a.Process
		if key != p.Instance() || p.BootID != s.BootID || p.Application == "" || p.PID <= 0 || p.StartTime == 0 {
			return fmt.Errorf("invalid Java attachment identity")
		}
		if p.PriorLoad {
			markers++
			if markers > protocol.MaxProcesses || a.Token != "" || a.Status != protocol.Unknown {
				return fmt.Errorf("invalid Java load history")
			}
			continue
		}
		token, err := hex.DecodeString(a.Token)
		if len(tokens) >= maxAttempts || err != nil || len(token) != 32 || tokens[a.Token] || p.UID == 0 || p.GID == 0 || !p.Eligible {
			return fmt.Errorf("invalid Java attachment identity or credential")
		}
		if a.Status != protocol.Unknown && a.Status != protocol.Attached && a.Status != protocol.Blocked {
			return fmt.Errorf("invalid Java attachment outcome")
		}
		tokens[a.Token] = true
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
	if len(data) >= 1<<20 {
		return fmt.Errorf("Java attachment state exceeds 1 MiB")
	}
	f, err := os.CreateTemp(j.dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), filepath.Join(j.dir, "state.json")); err != nil {
		return err
	}
	return syncDirectory(j.dir)
}

func (j *journal) close() { j.lock.UnlockAll() }

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
