// SPDX-License-Identifier: GPL-3.0-or-later

package netdataapi

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew(t *testing.T) {
	t.Run("valid writer", func(t *testing.T) {
		require.NotNil(t, New(&bytes.Buffer{}))
	})

	t.Run("nil writer", func(t *testing.T) {
		require.Panics(t, func() { New(nil) })
	})
}

func TestChart(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	opts := ChartOpts{
		TypeID:      "system",
		ID:          "cpu",
		Name:        "cpu_system",
		Title:       "CPU Usage",
		Units:       "percentage",
		Family:      "cpu",
		Context:     "system.cpu",
		ChartType:   "line",
		Priority:    1000,
		UpdateEvery: 1,
		Options:     "",
		Plugin:      "system",
		Module:      "cpu",
	}

	api.CHART(opts)

	expected := "CHART 'system.cpu' 'cpu_system' 'CPU Usage' 'percentage' 'cpu' 'system.cpu' " +
		"'line' '1000' '1' '' 'system' 'cpu'\n"

	require.Equal(t, expected, w.String())
}

func TestDimension(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	opts := DimensionOpts{
		ID:         "user",
		Name:       "user",
		Algorithm:  "absolute",
		Multiplier: 1,
		Divisor:    1,
		Options:    "",
	}

	api.DIMENSION(opts)

	expected := "DIMENSION 'user' 'user' 'absolute' '1' '1' ''\n"

	require.Equal(t, expected, w.String())
}

func TestCLABEL(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.CLABEL("key1", "value1", 1)

	expected := "CLABEL 'key1' 'value1' '1'\n"

	require.Equal(t, expected, w.String())
}

func TestCLABELCOMMIT(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.CLABELCOMMIT()

	expected := "CLABEL_COMMIT\n"

	require.Equal(t, expected, w.String())
}

func TestBEGIN(t *testing.T) {
	w := &bytes.Buffer{}
	New(w).BEGIN("system", "cpu")
	assert.Equal(t, "BEGIN 'system.cpu'\n", w.String())
}

func TestSET(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.SET("cpu_user", 42)

	expected := "SET 'cpu_user' = 42\n"

	require.Equal(t, expected, w.String())
}

func TestSETFLOAT(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.SETFLOAT("cpu_user", 42.42)

	expected := "SET 'cpu_user' = 42.42\n"

	require.Equal(t, expected, w.String())
}

func TestSETEMPTY(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.SETEMPTY("cpu_user")

	expected := "SET 'cpu_user' = \n"

	require.Equal(t, expected, w.String())
}

func TestVARIABLE(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.VARIABLE("var1", 100)
	api.VARIABLE("var2", 100.1)
	api.VARIABLE("nan", math.NaN())
	api.VARIABLE("pos_inf", math.Inf(1))
	api.VARIABLE("neg_inf", math.Inf(-1))

	expected := "VARIABLE CHART 'var1' = 100\nVARIABLE CHART 'var2' = 100.1\n" +
		"VARIABLE CHART 'nan' = nan\nVARIABLE CHART 'pos_inf' = nan\nVARIABLE CHART 'neg_inf' = nan\n"

	require.Equal(t, expected, w.String())
}

func TestEND(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.END()

	expected := "END\n\n"

	require.Equal(t, expected, w.String())
}

func TestDISABLE(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.DISABLE()

	expected := "DISABLE\n"

	require.Equal(t, expected, w.String())
}

func TestEMPTYLINE(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	require.NoError(t, api.EMPTYLINE())

	expected := "\n"

	require.Equal(t, expected, w.String())
}

func TestHOSTINFO(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	info := HostInfo{
		GUID:     "test-guid",
		Hostname: "test-host",
		Labels: map[string]string{
			"label2": "value2",
			"label1": "value1",
		},
	}

	api.HOSTINFO(info)

	expected := `
HOST_DEFINE 'test-guid' 'test-host'
HOST_LABEL 'label1' 'value1'
HOST_LABEL 'label2' 'value2'
HOST_DEFINE_END

`[1:]

	require.Equal(t, expected, w.String())
}

func TestHOST(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.HOST("test-guid")

	expected := "HOST 'test-guid'\n\n"

	require.Equal(t, expected, w.String())
}

func TestFUNCRESULT(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	result := FunctionResult{
		UID:             "test-uid",
		ContentType:     "text/plain",
		Payload:         "test payload",
		Code:            "200",
		ExpireTimestamp: "1234567890",
	}

	api.FUNCRESULT(result)

	expected := "FUNCTION_RESULT_BEGIN test-uid 200 text/plain 1234567890\ntest payload\nFUNCTION_RESULT_END\n\n"

	require.Equal(t, expected, w.String())
}

func TestCONFIGCREATE(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	opts := ConfigOpts{
		ID:                "test-config",
		Status:            "active",
		ConfigType:        "test",
		Path:              "/test/path",
		SourceType:        "file",
		Source:            "test.conf",
		SupportedCommands: "read,write",
	}

	api.CONFIGCREATE(opts)

	expected := "CONFIG test-config create active test /test/path file 'test.conf' 'read,write' 0x0000 0x0000\n\n"

	require.Equal(t, expected, w.String())
}

func TestCONFIGCREATEAcceptsWindowsSourcePath(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	require.NoError(t, api.TryCONFIGCREATE(ConfigOpts{
		ID:                "go.d:collector:module:job",
		Status:            "running",
		ConfigType:        "job",
		Path:              "/collectors/go.d/Jobs",
		SourceType:        "user",
		Source:            `discoverer=file_reader,file=C:\Program Files\Netdata\go.d\job.conf`,
		SupportedCommands: "schema get",
	}))

	require.Contains(
		t,
		w.String(),
		`'discoverer=file_reader,file=C:\Program Files\Netdata\go.d\job.conf'`,
	)
}

func TestCONFIGCREATERefusesUnsafeProtocolFields(t *testing.T) {
	base := ConfigOpts{
		ID:                "go.d:collector:module:job",
		Status:            "running",
		ConfigType:        "job",
		Path:              "/collectors/go.d/Jobs",
		SourceType:        "user",
		Source:            "file=/etc/netdata/go.d/job.conf",
		SupportedCommands: "schema get",
	}
	tests := map[string]ConfigOpts{
		"ID separator": func() ConfigOpts {
			opts := base
			opts.ID = "go.d:collector:module job"
			return opts
		}(),
		"status separator": func() ConfigOpts {
			opts := base
			opts.Status = "not running"
			return opts
		}(),
		"config type delimiter": func() ConfigOpts {
			opts := base
			opts.ConfigType = "operator's"
			return opts
		}(),
		"path separator": func() ConfigOpts {
			opts := base
			opts.Path = "/collectors/go.d/Service Discovery"
			return opts
		}(),
		"source type delimiter": func() ConfigOpts {
			opts := base
			opts.SourceType = "source=user"
			return opts
		}(),
		"quoted field delimiter": func() ConfigOpts {
			opts := base
			opts.Source = "file=/etc/netdata/go.d/operator's.conf"
			return opts
		}(),
		"quoted field line break": func() ConfigOpts {
			opts := base
			opts.Source = "file=/etc/netdata/go.d/job.conf\nCONFIG injected delete"
			return opts
		}(),
		"quoted field trailing escape": func() ConfigOpts {
			opts := base
			opts.Source = `file=C:\`
			return opts
		}(),
		"supported commands delimiter": func() ConfigOpts {
			opts := base
			opts.SupportedCommands = "schema operator's"
			return opts
		}(),
	}

	for name, opts := range tests {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			require.Error(t, New(&output).TryCONFIGCREATE(opts))
			require.Empty(t, output.String())
		})
	}
}

func TestCONFIGDELETE(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.CONFIGDELETE("test-config")

	expected := "CONFIG test-config delete\n\n"

	require.Equal(t, expected, w.String())
}

func TestCONFIGDELETERefusesUnsafeID(t *testing.T) {
	var output bytes.Buffer

	require.Error(t, New(&output).TryCONFIGDELETE("test config"))
	require.Empty(t, output.String())
}

func TestCONFIGSTATUS(t *testing.T) {
	w := &bytes.Buffer{}
	api := New(w)

	api.CONFIGSTATUS("test-config", "inactive")

	expected := "CONFIG test-config status inactive\n\n"

	require.Equal(t, expected, w.String())
}

func TestCONFIGSTATUSRefusesUnsafeFields(t *testing.T) {
	tests := map[string]struct {
		id     string
		status string
	}{
		"ID":     {id: "test config", status: "running"},
		"status": {id: "test-config", status: "not running"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			require.Error(t, New(&output).TryCONFIGSTATUS(test.id, test.status))
			require.Empty(t, output.String())
		})
	}
}

// plainWriter copies writes and exposes no AvailableBuffer, so the API formats into
// its own scratch buffer.
type plainWriter struct {
	data []byte
}

func (w *plainWriter) Write(p []byte) (int, error) {
	w.data = append(w.data, p...)
	return len(p), nil
}

func TestHotCommandsFormatWithoutAllocating(t *testing.T) {
	sample := NewSampleTime(time.Unix(1700000000, 250000000))
	emit := func(api *API) {
		api.CHART(ChartOpts{
			TypeID:      "type",
			ID:          "id",
			Title:       "title",
			Priority:    70000,
			UpdateEvery: 1,
		})
		api.DIMENSION(DimensionOpts{
			ID:         "dim",
			Name:       "dim",
			Algorithm:  "absolute",
			Multiplier: -1,
			Divisor:    1000,
		})
		api.CLABEL("key", "value", 1)
		api.HOST("guid")
		api.BEGIN("type", "id")
		api.SET("int", -1234567890)
		api.SETFLOAT("float", 0.25)
		api.SETEMPTY("empty")
		api.VARIABLE("var", 1.5)
		api.END()
		api.ENDTimed(sample)
	}

	buffered := &bytes.Buffer{}
	plain := &plainWriter{}
	emit(New(buffered))
	emit(New(plain))
	require.Equal(t, buffered.String(), string(plain.data), "writer kind changed the emitted bytes")

	for name, reset := range map[string]func() *API{
		"available buffer": func() *API { buffered.Reset(); return New(buffered) },
		"plain writer":     func() *API { plain.data = plain.data[:0]; return New(plain) },
	} {
		t.Run(name, func(t *testing.T) {
			api := reset()
			emit(api)
			allocs := testing.AllocsPerRun(100, func() {
				if name == "available buffer" {
					buffered.Reset()
				} else {
					plain.data = plain.data[:0]
				}
				emit(api)
			})
			assert.Zero(t, allocs)
		})
	}
}

func TestCONFIGRestore(t *testing.T) {
	var out bytes.Buffer
	api := New(&out)
	opts := ConfigOpts{
		ID:                "test",
		Status:            "accepted",
		ConfigType:        "single",
		Path:              "/jobs",
		SourceType:        "user",
		Source:            "file",
		SupportedCommands: "get",
		Restore:           ConfigRestore{Generation: "g1", Role: "request"},
	}
	require.NoError(t, api.TryCONFIGCREATE(opts))
	require.NoError(t, api.TryCONFIGSTATUSGeneration("test", "running", "g1"))
	require.NoError(t, api.TryCONFIGUNLIST("test", "g1"))
	require.NoError(t, api.TryCONFIGDELETEGeneration("test", "g1"))
	assert.Equal(t, "CONFIG test create accepted single /jobs user 'file' 'get' 0x0000 0x0000 restore-v1 g1 request\n\n"+
		"CONFIG test status running restore-v1 g1\n\nCONFIG test delete restore-v1 g1 unlist\n\nCONFIG test delete restore-v1 g1\n\n", out.String())
	out.Reset()
	for _, invalid := range []ConfigRestore{
		{Role: "request"},
		{Generation: "g1"},
		{Generation: "g1", Role: "extra"},
		{Generation: "g1 g2", Role: "added"},
		{Generation: strings.Repeat("x", 64), Role: "publish"},
	} {
		opts.Restore = invalid
		require.Error(t, api.TryCONFIGCREATE(opts))
	}
	require.Error(t, api.TryCONFIGSTATUSGeneration("test", "running", "x\ny"))
	require.Error(t, api.TryCONFIGDELETEGeneration("test", strings.Repeat("x", 64)))
	require.Error(t, api.TryCONFIGUNLIST("test", ""))
	require.Error(t, api.TryCONFIGUNLIST("test", "g1\ng2"))
	require.Error(t, api.TryCONFIGUNLIST("test id", "g1"))
	assert.Empty(t, out.String())
	require.NoError(t, api.TryCONFIGDELETEGeneration("test", strings.Repeat("x", 63)))
}
