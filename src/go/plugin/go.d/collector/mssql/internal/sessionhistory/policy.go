// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Limits of a stream, unless the job says otherwise.
const (
	DefaultMaxSize     = 2 << 30
	DefaultMaxDuration = 30 * 24 * time.Hour
)

const (
	policyName    = "policy.json"
	policyVersion = 1
	maxPolicySize = 64 << 10
)

var errInvalidPolicy = errors.New("invalid session history policy")

// storedPolicy is what a stream needs when its job is gone: the name to show and the limits to keep.
type storedPolicy struct {
	Version int                 `json:"version"`
	Job     string              `json:"job"`
	Policy  eventjournal.Policy `json:"policy"`
}

// DefaultPolicy returns the default limits.
func DefaultPolicy() eventjournal.Policy {
	policy, _ := eventjournal.RetentionConfig{
		MaxDuration: new(DefaultMaxDuration.String()),
	}.Policy(DefaultMaxSize)
	return policy
}

func readPolicy(dir string) (storedPolicy, error) {
	data, err := safefile.ReadNoFollow(filepath.Join(dir, policyName), maxPolicySize)
	if errors.Is(err, safefile.ErrTooLarge) {
		return storedPolicy{}, fmt.Errorf("%w: %w", errInvalidPolicy, err)
	}
	if err != nil {
		return storedPolicy{}, err
	}
	var stored storedPolicy
	if err := json.Unmarshal(data, &stored); err != nil ||
		stored.Version != policyVersion || stored.Job == "" || stored.Policy.MaxSize == 0 ||
		stored.Policy.MaxDuration <= 0 {
		return storedPolicy{}, errInvalidPolicy
	}
	return stored, nil
}

func savePolicy(dir string, policy storedPolicy) error {
	data, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	if err := safefile.EnsureDir(dir, safefile.Mode{
		Perm: 0o750,
	}); err != nil {
		return err
	}
	if err := safefile.Replace(filepath.Join(dir, policyName), data, safefile.Mode{
		Perm: 0o640,
	}); err != nil {
		return err
	}
	return safefile.SyncDir(dir)
}

// streamName returns the directory name for a job. The hash keeps names apart that differ only in what the readable
// part loses, and keeps clear of the names that Windows reserves. The readable part is short, because the path of a
// journal file adds about 150 characters to it, and Windows Server 2016 allows 259 in all.
func streamName(job string) string {
	const maxReadable = 24
	readable := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		case r >= 'A' && r <= 'Z':
			return r - 'A' + 'a'
		default:
			return '_'
		}
	}, job)
	sum := sha256.Sum256([]byte(job))
	return readable[:min(len(readable), maxReadable)] + "-" + hex.EncodeToString(sum[:4])
}
