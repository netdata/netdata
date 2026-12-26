// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/stretchr/testify/require"
)

func TestFunctionPublicationFrame(t *testing.T) {
	var output bytes.Buffer
	owner, err := lifecycle.NewFrameOwner(&output)
	require.NoError(t, err)
	port, err := NewFramePublicationPort(owner)
	require.NoError(t, err)
	record := methodPublicationRecord("module:method", "module", funcapi.FunctionConfig{
		ID:               "method",
		Help:             "method help",
		RequireSameSpace: true,
	}, 3)
	require.NoError(t, port.Publish(record))
	require.NoError(t, port.Withdraw(record.Name))

	want := "" +
		"FUNCTION GLOBAL \"module:method\" 60 \"method help\" \"top\" 0x0003 100 3\n\n" +
		"FUNCTION_DEL GLOBAL \"module:method\"\n\n"
	require.EqualValues(t, want, output.String())
}

func TestFunctionRegistrationOverrides(t *testing.T) {
	base := funcapi.FunctionConfig{ID: "snapshot", Help: "Live snapshot", RawRequest: true, RequireCloud: true}
	for name, test := range map[string]struct {
		version, timeout int
		frame            string
	}{
		"raw defaults":    {0, 0, `FUNCTION GLOBAL "module:snapshot" 60 "Live snapshot" "top" 0x0013 100 3`},
		"v1":              {1, 0, `FUNCTION GLOBAL "module:snapshot" 60 "Live snapshot" "top" 0x0013 100 1`},
		"timeout":         {0, 5, `FUNCTION GLOBAL "module:snapshot" 5 "Live snapshot" "top" 0x0013 100 3`},
		"v1 with timeout": {1, 5, `FUNCTION GLOBAL "module:snapshot" 5 "Live snapshot" "top" 0x0013 100 1`},
	} {
		t.Run(name, func(t *testing.T) {
			method := base
			method.Version = test.version
			method.TimeoutSeconds = test.timeout
			_, err := validateConfiguredMethods("module", []funcapi.FunctionConfig{method})
			require.NoError(t, err)
			frame, err := encodeFunctionRegistration(methodPublicationRecord("module:snapshot", "module", method, 1))
			require.NoError(t, err)
			require.Equal(t, test.frame+"\n\n", string(frame))
		})
	}
}

func TestFunctionWithdrawalUsesRegistrationNameBytes(t *testing.T) {
	name := "module:\u0085method"
	registration, err := encodeFunctionRegistration(PublicationRecord{
		Name:       name,
		Generation: 1,
		Timeout:    1,
		Help:       "help",
		Tags:       "top",
		Access:     "0x0000",
	})
	require.NoError(t, err)
	withdrawal, err := encodeFunctionWithdrawal(name)
	require.NoError(t, err)

	require.Contains(t, string(registration), `"`+name+`"`)
	require.Equal(t, "FUNCTION_DEL GLOBAL \""+name+"\"\n\n", string(withdrawal))
}

func TestFunctionPublicationFrameRejectsInjection(t *testing.T) {
	tests := map[string]struct {
		mutate func(*PublicationRecord)
	}{
		"quote in name": {
			mutate: func(record *PublicationRecord) { record.Name = `module:"method` },
		},
		"space in name": {
			mutate: func(record *PublicationRecord) { record.Name = "module: method" },
		},
		"backslash in name": {
			mutate: func(record *PublicationRecord) { record.Name = `module:\method` },
		},
		"newline in help": {
			mutate: func(record *PublicationRecord) { record.Help = "help\nFUNCTION_DEL" },
		},
		"nul in tags": {
			mutate: func(record *PublicationRecord) { record.Tags = "top\x00hidden" },
		},
		"uppercase access": {
			mutate: func(record *PublicationRecord) { record.Access = "0x00AF" },
		},
		"wide access": {
			mutate: func(record *PublicationRecord) { record.Access = "0x00000" },
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			owner, err := lifecycle.NewFrameOwner(&output)
			require.NoError(t, err)
			port, err := NewFramePublicationPort(owner)
			require.NoError(t, err)
			record := PublicationRecord{
				Name:       "module:method",
				Generation: 1,
				Timeout:    1,
				Help:       "help",
				Tags:       "top",
				Access:     "0x0000",
			}
			test.mutate(&record)

			publishErr := port.Publish(record)
			require.Error(t, publishErr)

			require.EqualValues(t, 0, output.Len())
		})
	}
}

func TestFunctionPublicationFramesRespectPluginsDLineLimit(t *testing.T) {
	registration := PublicationRecord{
		Name:       "module:method",
		Generation: 1,
		Timeout:    1,
		Tags:       "top",
		Access:     "0x0000",
	}
	base, err := encodeFunctionRegistration(registration)
	require.NoError(t, err)
	registration.Help = strings.Repeat("h", maximumDeclarationMetadataBytes-(len(base)-2))
	exact, err := encodeFunctionRegistration(registration)
	require.NoError(t, err)
	require.Len(t, exact, maximumDeclarationMetadataBytes+2)

	registration.Help += "h"
	_, err = encodeFunctionRegistration(registration)
	require.Error(t, err)

	const withdrawalOverhead = len(`FUNCTION_DEL GLOBAL ""`)
	name := strings.Repeat("n", maximumDeclarationMetadataBytes-withdrawalOverhead)
	exact, err = encodeFunctionWithdrawal(name)
	require.NoError(t, err)
	require.Len(t, exact, maximumDeclarationMetadataBytes+2)

	_, err = encodeFunctionWithdrawal(name + "n")
	require.Error(t, err)
}

func TestFunctionPublicationFrameCommitFailurePoisonsOwner(t *testing.T) {
	writer := &failingFunctionFrameWriter{
		err: errors.New("write failed"),
	}
	owner, err := lifecycle.NewFrameOwner(writer)
	require.NoError(t, err)
	port, err := NewFramePublicationPort(owner)
	require.NoError(t, err)
	record := PublicationRecord{
		Name:       "module:method",
		Generation: 1,
		Timeout:    1,
		Help:       "help",
		Tags:       "top",
		Access:     "0x0000",
	}
	require.Error(t, port.Publish(record))

	census := owner.Census()
	require.True(t, census.Poisoned)
}

type failingFunctionFrameWriter struct {
	err error
}

func (fffw *failingFunctionFrameWriter) Write(_ []byte) (int, error) {
	return 0, fffw.err
}
