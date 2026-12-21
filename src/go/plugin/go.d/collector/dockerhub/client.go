// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// repository is the part of a Docker Hub repository document that the collector charts. Numbers are pointers, so a
// missing or null field leaves a gap instead of a zero.
type repository struct {
	Status      *int64    `json:"status"`
	StarCount   *int64    `json:"star_count"`
	PullCount   *int64    `json:"pull_count"`
	LastUpdated time.Time `json:"last_updated"`
}

func (c *Collector) fetchRepository(ctx context.Context, url string) (*repository, error) {
	cfg := c.RequestConfig
	cfg.URL = url
	req, err := web.NewHTTPRequest(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	var repo repository
	if err := web.DoHTTP(c.httpClient).OnNokCode(readDockerHubError).RequestJSON(req, &repo); err != nil {
		return nil, err
	}
	if repo.LastUpdated.IsZero() {
		return nil, fmt.Errorf("'%s' returned no 'last_updated' field", req.URL.Redacted())
	}
	return &repo, nil
}

// readDockerHubError adds the reason that Docker Hub gives in the body of a failed request to the error, such as
// {"message":"object not found","errinfo":{}} or, for a request over the rate limit, {"detail": "Rate limit exceeded"}.
func readDockerHubError(resp *http.Response) (bool, error) {
	var body struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, nil
	}
	if reason := cmp.Or(body.Message, body.Detail); reason != "" {
		return false, errors.New(reason)
	}
	return false, nil
}
