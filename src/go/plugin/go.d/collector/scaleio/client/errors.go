// SPDX-License-Identifier: GPL-3.0-or-later

package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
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

// readAPIError adds the reason that the gateway gives in the response body, if any, to the status code error.
func readAPIError(resp *http.Response) (bool, error) {
	var apiError struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&apiError); err != nil || apiError.Message == "" {
		return false, nil
	}
	return false, errors.New(apiError.Message)
}

func explainLoginError(err error) error {
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		return withPublicMessage("the gateway rejected the user name or password", err)
	case web.IsStatusCode(err, http.StatusPreconditionRequired):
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
	if web.IsStatusCode(err, http.StatusUnauthorized) {
		return withPublicMessage("the gateway rejected the token that it issued a moment ago", err)
	}
	return err
}

// withPublicMessage adds a message that Netdata shows for every job. The details of err stay hidden for jobs that use
// secret references.
func withPublicMessage(message string, err error) error {
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
