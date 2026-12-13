// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	stateName     = "coverage.json"
	policyVersion = 3
	maxStateSize  = 512 << 10 // Allow the previous, larger coverage formats during upgrade.
)

var errInvalidPolicy = errors.New("invalid DNS history retention policy")

type storedPolicy struct {
	Version int                 `json:"version"`
	Policy  eventjournal.Policy `json:"policy"`
}

func readStoredPolicy(dir string) (storedPolicy, error) {
	file, err := safefile.ReadNoFollow(filepath.Join(dir, stateName), maxStateSize)
	if errors.Is(err, safefile.ErrTooLarge) {
		return storedPolicy{}, fmt.Errorf("%w: %w", errInvalidPolicy, err)
	}
	if err != nil {
		return storedPolicy{}, err
	}
	// Only the policy is imported from previous versions. In particular,
	// an older process's wall windows cannot certify the current capture.
	var s storedPolicy
	if err := json.Unmarshal(file, &s); err != nil || s.Version < 1 || s.Version > policyVersion || !finitePolicy(s.Policy) {
		return storedPolicy{}, errInvalidPolicy
	}
	return s, nil
}

func savePolicy(dir string, policy eventjournal.Policy) error {
	file, err := json.Marshal(storedPolicy{Version: policyVersion, Policy: policy})
	if err != nil {
		return err
	}
	if err := safefile.Replace(filepath.Join(dir, stateName), file, safefile.Mode{Perm: 0o600}); err != nil {
		return err
	}
	return safefile.SyncDir(dir)
}

// A crash during atomic replacement can leave one package-owned temporary
// file. Remove such files under the process owner's exclusive lease.
func prunePolicyTemps(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range files {
		name := entry.Name()
		if !strings.HasPrefix(name, stateName+".") || !strings.HasSuffix(name, ".tmp") ||
			!entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func finitePolicy(policy eventjournal.Policy) bool {
	return policy.MaxSize > 0 && policy.MaxDuration > 0 && policy.RotationSize > 0
}

func defaultPolicy() eventjournal.Policy {
	age := DefaultMaxDuration.String()
	policy, _ := (eventjournal.RetentionConfig{MaxDuration: &age}).Policy(DefaultMaxSize)
	policy.RotationDuration = DefaultRotationDuration
	return policy
}
