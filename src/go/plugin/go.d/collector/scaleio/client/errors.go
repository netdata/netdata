// SPDX-License-Identifier: GPL-3.0-or-later

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

var errNotToken = errors.New("not a token")

func decodeToken(body io.Reader) (string, error) {
	bs, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	token := strings.Trim(strings.TrimSpace(string(bs)), `"`)
	// Another web server can answer any path with an HTML page.
	if token == "" || strings.ContainsAny(token, " \t\r\n<>{}") {
		return "", errNotToken
	}
	return token, nil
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
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, nil
	}
	var body struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Message == "" {
		body.Message = http.StatusText(resp.StatusCode)
	}
	return false, &statusError{
		code:   resp.StatusCode,
		reason: body.Message,
	}
}

func explainLoginError(err error) error {
	switch {
	case hasStatus(err, http.StatusUnauthorized):
		return withPublicMessage("the gateway rejected the user name or password", err)
	case hasStatus(err, http.StatusPreconditionRequired):
		return withPublicMessage("the gateway cannot open a secure connection to the MDM", err)
	case errors.Is(err, errNotToken):
		return withPublicMessage(
			"the login response has no token; check that 'url' is the address of a ScaleIO gateway",
			err,
		)
	default:
		return err
	}
}

func explainTokenError(err error) error {
	if hasStatus(err, http.StatusUnauthorized) {
		return withPublicMessage("the gateway rejected the token that it issued a moment ago", err)
	}
	return err
}

// withPublicMessage adds a message that Netdata shows for every job. The details of err stay hidden for jobs that use
// secret references.
func withPublicMessage(message string, err error) error {
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
