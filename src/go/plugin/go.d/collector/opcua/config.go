// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gopcua/opcua/ua"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	URL                string           `yaml:"url"                           json:"url"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	SecurityPolicy     string           `yaml:"security_policy,omitempty"     json:"security_policy"`
	SecurityMode       string           `yaml:"security_mode,omitempty"       json:"security_mode"`
	ClientCert         string           `yaml:"client_cert,omitempty"         json:"client_cert"`
	ClientKey          string           `yaml:"client_key,omitempty"          json:"client_key"`
	ServerCert         string           `yaml:"server_cert,omitempty"         json:"server_cert"`
	Username           string           `yaml:"username,omitempty"            json:"username"`
	Password           string           `yaml:"password,omitempty"            json:"password"`
	Tags               []TagConfig      `yaml:"tags"                          json:"tags"`
}

type TagConfig struct {
	plctag.Config `yaml:",inline" json:""`

	NodeID string `yaml:"node_id" json:"node_id"`
}

const (
	policyNone = "None"

	modeNone           = "None"
	modeSign           = "Sign"
	modeSignAndEncrypt = "SignAndEncrypt"
)

var (
	// The OPC Foundation deprecated Basic128Rsa15 and Basic256, which rely on SHA-1.
	policies = []string{policyNone, "Basic256Sha256", "Aes128_Sha256_RsaOaep", "Aes256_Sha256_RsaPss"}
	modes    = map[string]ua.MessageSecurityMode{
		modeNone:           ua.MessageSecurityModeNone,
		modeSign:           ua.MessageSecurityModeSign,
		modeSignAndEncrypt: ua.MessageSecurityModeSignAndEncrypt,
	}
)

func defaultConfig() Config {
	return Config{
		URL:            "opc.tcp://127.0.0.1:4840",
		Timeout:        confopt.Duration(5 * time.Second),
		SecurityPolicy: policyNone,
		SecurityMode:   modeNone,
	}
}

func (c *Config) validate() error {
	var errs []error

	if u, err := url.Parse(c.URL); err != nil || u.Scheme != "opc.tcp" || u.Hostname() == "" {
		errs = append(errs, errors.New("'url' must look like opc.tcp://host:4840"))
	}
	if c.Timeout.Duration() <= 0 {
		errs = append(errs, errors.New("'timeout' must be positive"))
	}
	if !slices.Contains(policies, c.SecurityPolicy) {
		errs = append(errs, fmt.Errorf("'security_policy' must be one of %s", strings.Join(policies, ", ")))
	}
	if _, ok := modes[c.SecurityMode]; !ok {
		errs = append(errs, fmt.Errorf("'security_mode' must be one of %s, %s, %s", modeNone, modeSign, modeSignAndEncrypt))
	}
	if (c.SecurityPolicy == policyNone) != (c.SecurityMode == modeNone) {
		errs = append(errs, errors.New("set both 'security_policy' and 'security_mode', or leave both at None"))
	}
	if c.SecurityMode != modeNone && (c.ClientCert == "" || c.ClientKey == "") {
		errs = append(errs, errors.New("a secure connection needs 'client_cert' and 'client_key'"))
	}
	if c.Password != "" && c.Username == "" {
		errs = append(errs, errors.New("'password' is set without 'username'"))
	}

	common := make([]plctag.Config, 0, len(c.Tags))
	for i, tag := range c.Tags {
		common = append(common, tag.Config)
		if err := checkNodeID(tag.NodeID); err != nil {
			errs = append(errs, fmt.Errorf("tags[%d] (%q): invalid 'node_id' %q: %w", i+1, tag.Name, tag.NodeID, err))
		}
	}
	errs = append(errs, plctag.Validate(common))

	return errors.Join(errs...)
}

// parseNodeID parses the standard string form of a node ID, which names the namespace by its number (ns=2;s=Speed) or
// by its URI (nsu=http://plant.example;s=Speed). A URI becomes the number it has in namespaces.
func parseNodeID(nodeID string, namespaces []string) (*ua.NodeID, error) {
	uri, id, ok := splitNamespaceURI(nodeID)
	if ok {
		index := slices.Index(namespaces, uri)
		if index < 0 {
			return nil, fmt.Errorf("the server has no namespace %q", uri)
		}
		// Not ua.ParseExpandedNodeID: the ID it returns announces a URI in its encoding, which a read request does not
		// have, and servers fail to decode it.
		nodeID = fmt.Sprintf("ns=%d;%s", index, id)
	}
	if strings.TrimSpace(nodeID) == "" {
		return nil, errors.New("empty node ID")
	}
	return ua.ParseNodeID(nodeID)
}

func splitNamespaceURI(nodeID string) (uri, id string, ok bool) {
	rest, ok := strings.CutPrefix(nodeID, "nsu=")
	if !ok {
		return "", "", false
	}
	uri, id, _ = strings.Cut(rest, ";")
	return uri, id, true
}

// checkNodeID validates the form. Only the server knows which namespaces exist.
func checkNodeID(nodeID string) error {
	uri, id, ok := splitNamespaceURI(nodeID)
	if ok && (uri == "" || id == "") {
		return errors.New("expected nsu=<namespace URI>;<identifier>")
	}
	_, err := parseNodeID(nodeID, []string{uri})
	return err
}
