// SPDX-License-Identifier: GPL-3.0-or-later

package ha

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/ha/controlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/netdata/netdata/go/plugins/plugin/ha/statusfunc"
)

type noGroups struct{}

func (noGroups) Groups() []status.Group { return nil }

// The integration page documents every Function the plugin registers, by its public name, with its parameters and,
// for ha-status, the columns of its default view. The operator Functions take raw requests, so only their
// parameters are compared.
func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile(filepath.Join("collector", "group", "metadata.yaml"))
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Module:  "ha",
		Methods: slices.Concat(statusfunc.Declarations(), controlfunc.Declarations()),
		Handler: statusfunc.New(noGroups{}),
	})
}
