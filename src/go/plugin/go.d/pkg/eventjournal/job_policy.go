// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

const (
	policyName    = "policy.json"
	policyVersion = 1
	maxPolicySize = 64 << 10
)

var errInvalidPolicy = errors.New("invalid journal job policy")

// storedPolicy is what a stream needs when its job is gone: the name to show and the limits to keep.
type storedPolicy struct {
	Version int    `json:"version"`
	Job     string `json:"job"`
	Policy  Policy `json:"policy"`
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

// Only directories in the job layout participate in discovery and retirement.
var jobStreamDirectory = regexp.MustCompile(`^[a-z0-9_-]{1,24}-[0-9a-f]{8}$`)

// JobStreamName returns the directory name for a job. The hash keeps names apart that differ only in what the readable
// part loses, and keeps clear of the names that Windows reserves. The readable part is short, because the path of a
// journal file adds about 150 characters to it, and Windows Server 2016 allows 259 in all.
func JobStreamName(job string) string {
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

// A missing or malformed policy must not keep history forever. On an I/O
// failure leave the history alone and retry when the limits are readable.
func loadJobPolicy(dir string) (storedPolicy, error) {
	stored, err := readPolicy(dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errInvalidPolicy) {
		return storedPolicy{}, nil
	}
	if err != nil {
		return storedPolicy{}, fmt.Errorf("read the limits of the journal: %w", err)
	}
	return stored, nil
}

func (o *jobSlot[T]) retainedLimits(dir string, fallback Policy) (Policy, error) {
	stored, err := loadJobPolicy(dir)
	if err != nil {
		return Policy{}, err
	}
	// A failed policy read leaves the archives unchanged. Once we return
	// a policy, recovery and retention can change them even if the open fails.
	o.confirmed = false
	if stored.Job == "" {
		return fallback, nil
	}
	return stored.Policy, nil
}

func (r *JobRecorder[T]) saveLimits(dir string, policy Policy) (Policy, error) {
	stored, err := loadJobPolicy(dir)
	if err != nil {
		return Policy{}, err
	}
	if stored.Job != "" && stored.Job != r.Stream.Job {
		return Policy{}, errors.New("journal directory belongs to another job")
	}
	// This callback runs under the file lease, immediately before the
	// first possible mutation. Failed preparation leaves prior reads valid.
	r.slot.confirmed = false
	wanted := storedPolicy{
		Version: policyVersion,
		Job:     r.Stream.Job,
		Policy:  policy,
	}
	if stored != wanted {
		if err := savePolicy(dir, wanted); err != nil {
			return Policy{}, fmt.Errorf("save the limits of the journal: %w", err)
		}
	}
	return policy, nil
}
