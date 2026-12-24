// SPDX-License-Identifier: GPL-3.0-or-later

package client

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

var errNoSessionID = errors.New("no session ID")

func decodeSessionID(body io.Reader) (string, error) {
	bs, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	var session struct {
		ID string `json:"value"`
	}
	// Another web server can answer any path with an HTML page.
	if err := json.Unmarshal(bs, &session); err != nil || session.ID == "" {
		return "", errNoSessionID
	}
	return session.ID, nil
}

// statusError is the reason for an unsuccessful response. The caller adds the status code to the message.
type statusError struct {
	code   int
	reason string
}

func (e *statusError) Error() string { return e.reason }

func hasStatus(err error, code int) bool {
	statusErr, ok := errors.AsType[*statusError](err)
	return ok && statusErr.code == code
}

// readStatusError takes the reason from the response body, or the standard text of the status code if there is none.
func readStatusError(resp *http.Response) (bool, error) {
	var body struct {
		Value struct {
			Messages []struct {
				Text string `json:"default_message"`
			} `json:"messages"`
		} `json:"value"`
	}
	var reason string
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && len(body.Value.Messages) > 0 {
		reason = body.Value.Messages[0].Text
	}
	return false, &statusError{
		code:   resp.StatusCode,
		reason: cmp.Or(reason, http.StatusText(resp.StatusCode)),
	}
}

func explainLoginError(err error) error {
	switch {
	case hasStatus(err, http.StatusUnauthorized):
		return withPublicMessage("the appliance rejected the username or password", err)
	case hasStatus(err, http.StatusNotFound), errors.Is(err, errNoSessionID):
		return withPublicMessage(
			"the server did not create a session; check that 'url' is the base address of a vCenter Server Appliance",
			err,
		)
	default:
		return err
	}
}

func explainHealthError(err error) error {
	if hasStatus(err, http.StatusForbidden) {
		return withPublicMessage("the user has no permission to read the health of the appliance", err)
	}
	return err
}

// withPublicMessage adds a message that Netdata shows for every job. The details of err stay hidden for jobs that use
// secret references.
func withPublicMessage(message string, err error) error {
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
