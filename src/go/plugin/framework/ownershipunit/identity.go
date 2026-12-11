// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
)

// TargetIdentity is what a collector declares, from configuration alone,
// about the target of a job (see collectorapi.TargetIdentifier). The zero
// value declares nothing.
type TargetIdentity struct {
	// NodeGUID is the node the job's metrics go to, when its configuration
	// fixes it (a node the collector creates from configured values).
	NodeGUID string
	// Input identifies the target: for example an address and a port. It
	// MUST NOT hold credentials. Values are hashed as the collector returns
	// them; the collector canonicalizes its own spelling.
	Input map[string]string
}

// IsZero reports whether the identity declares nothing.
func (ti TargetIdentity) IsZero() bool { return ti.NodeGUID == "" && len(ti.Input) == 0 }

// ConfigRejection is a declaration error that refuses the configuration of a
// shared job: the job is valid unshared, but not when shared, whatever its
// unit. Resolve fails the job with it even when a manual name fixes the unit.
type ConfigRejection struct {
	message string
}

// RejectConfig returns a configuration rejection. The message is shown to
// operators as is, so it MUST quote no configured value.
func RejectConfig(message string) error {
	return &ConfigRejection{
		message: message,
	}
}

func (e *ConfigRejection) Error() string { return e.message }

// targetDomain versions the target hash encoding. Changing it changes every
// target identifier.
const targetDomain = "netdata-ownership-target-v1"

// targetHashBytes is the length of the hash in an identifier: 128 bits.
const targetHashBytes = 16

var inputKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// TargetHash returns the lowercase hex hash of a target identity input: SHA-256
// over the domain string, a NUL byte, then each key in byte order with its
// value, every key and value preceded by its length as an unsigned varint. The
// first 16 bytes of the digest are kept.
func TargetHash(input map[string]string) (string, error) {
	if len(input) == 0 {
		return "", errors.New("target identity input is empty")
	}
	keys := make([]string, 0, len(input))
	for k := range input {
		if !inputKeyRE.MatchString(k) {
			return "", fmt.Errorf("target identity input key %q must be lowercase letters, digits and '_'", k)
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)

	h := sha256.New()
	h.Write([]byte(targetDomain))
	h.Write([]byte{0})
	var n [binary.MaxVarintLen64]byte
	write := func(s string) {
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(s)))])
		h.Write([]byte(s))
	}
	for _, k := range keys {
		write(k)
		write(input[k])
	}
	return hex.EncodeToString(h.Sum(nil)[:targetHashBytes]), nil
}

// Unit identifier types, in resolution order.
const (
	TypeManual = "manual"
	TypeNode   = "node"
	TypeTarget = "target"
	TypeJob    = "job"
)

func manualID(name string) string { return TypeManual + ":" + name }

// canonicalGUID returns a node GUID in canonical lowercase form.
func canonicalGUID(guid string) (string, error) {
	parsed, err := uuid.Parse(guid)
	if err != nil {
		return "", errors.New("node GUID is not a valid UUID")
	}
	return parsed.String(), nil
}

func targetID(plugin, module string, input map[string]string) (string, error) {
	hash, err := TargetHash(input)
	if err != nil {
		return "", err
	}
	return TypeTarget + ":" + plugin + ":" + module + ":" + hash, nil
}

func jobID(plugin, module, job string) (string, error) {
	if strings.Contains(job, ":") {
		return "", errors.New("job name contains ':'")
	}
	if strings.ContainsRune(job, 0) {
		return "", errors.New("job name contains a NUL byte")
	}
	id := TypeJob + ":" + plugin + ":" + module + ":" + job
	if !ownership.ValidUnitID(id) {
		return "", fmt.Errorf("the job name is too long to identify a shared job; set %s.name", OptionKey)
	}
	return id, nil
}
