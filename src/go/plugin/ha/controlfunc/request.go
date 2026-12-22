// SPDX-License-Identifier: GPL-3.0-or-later

package controlfunc

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// transportFields are the Cloud UI table's request fields that carry no input.
var transportFields = []string{"selections", "timeout", "last", "_auxiliary"}

// requestSources records where a request's inputs came from: key:value arguments are an API caller's, the payload's
// selections are the dashboard's choices and filters.
type requestSources struct {
	args       []string
	selections []string
}

func sources(req funcapi.RawMethodRequest) requestSources {
	var in requestSources
	for _, arg := range req.Args {
		if sep := strings.IndexAny(arg, ":="); sep >= 0 {
			in.args = append(in.args, arg[:sep])
		}
	}
	// ParseRawParams has accepted the payload, so it is empty or a JSON object.
	var payload struct {
		Selections map[string]json.RawMessage `json:"selections"`
	}
	if json.Unmarshal(req.Payload, &payload) == nil {
		for name := range payload.Selections {
			in.selections = append(in.selections, name)
		}
	}
	return in
}

// chosen reports whether the request names its group by a choice of the dashboard's group list: the group comes from
// the payload's selections and no argument names one. ParseRawParams takes it from the same place.
func (in requestSources) chosen() bool {
	return !slices.Contains(in.args, paramGroup) && slices.Contains(in.selections, paramGroup)
}

// unsupported returns the first input that is not the group, a field of the Cloud UI table's request, or one of its
// filters (the search term, the column filters), which the dashboard applies itself. An argument other than the group
// and a blank search term is refused, so a misspelled argument is refused instead of changing nothing.
func (in requestSources) unsupported(params funcapi.RawParams) (string, bool) {
	for _, name := range params.Names() {
		switch {
		case name == paramGroup:
			continue
		case slices.Contains(in.args, name):
			if value, err := params.Text(name); name == funcapi.ParamQuery && err == nil &&
				strings.TrimSpace(value) == "" {
				continue
			}
		case slices.Contains(transportFields, name), name == funcapi.ParamQuery:
			continue
		case slices.Contains(in.selections, name) && slices.ContainsFunc(columns(), func(c funcapi.ColumnMeta) bool {
			return c.Name == name
		}):
			continue
		}
		return name, true
	}
	return "", false
}

func permitted(permissions string) bool {
	mask, err := strconv.ParseUint(permissions, 0, 64)
	return err == nil && mask&adminAccess == adminAccess
}
