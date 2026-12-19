// SPDX-License-Identifier: GPL-3.0-or-later

package tensorust_research

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type item struct {
	ID         string    `json:"id"`
	SampleID   string    `json:"sample_id"`
	Product    string    `json:"product"`
	ObservedAt time.Time `json:"observed_at"`
	Salary     *string   `json:"salary"`
	Likes      *int64    `json:"likes"`
	Comments   *int64    `json:"comments"`
}

type coverage struct {
	ID         string    `json:"id"`
	Product    string    `json:"product"`
	ObservedAt time.Time `json:"observed_at"`
	ItemCount  *int      `json:"item_count"`
	CapReached *bool     `json:"cap_reached"`
}

type sample struct {
	Items    []item    `json:"items"`
	Coverage *coverage `json:"sample_status"`
}

func (c *Collector) scrape(ctx context.Context) (*sample, error) {
	endpoint, err := url.Parse(c.baseURL + c.Source)
	if err != nil {
		return nil, errors.New("invalid public research endpoint")
	}
	params := endpoint.Query()
	params.Set("format", "json")
	params.Set("channel", "netdata")
	switch c.Source {
	case "linkedin-jobs":
		params.Set("keywords", strings.TrimSpace(c.Keywords))
		params.Set("location", strings.TrimSpace(c.Location))
	case "instagram-posts":
		params.Set("target", strings.TrimSpace(c.Target))
	}
	endpoint.RawQuery = params.Encode()
	req, err := web.NewHTTPRequest(ctx, web.RequestConfig{URL: endpoint.String()})
	if err != nil {
		return nil, errors.New("could not create public research request")
	}

	var result sample
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &result); err != nil {
		if web.IsStatusCode(err, http.StatusTooManyRequests) || web.IsStatusCode(err, http.StatusServiceUnavailable) {
			return nil, errors.New("public research feed temporarily unavailable (rate limited or upstream unavailable)")
		}
		return nil, errors.New("public research request failed")
	}
	if err := result.validate(c.Source); err != nil {
		return nil, err
	}
	return &result, nil
}

func (s *sample) validate(source string) error {
	status := s.Coverage
	if status == nil || s.Items == nil || status.Product != source ||
		status.ID == "" || status.ObservedAt.IsZero() || status.ItemCount == nil ||
		status.CapReached == nil || *status.ItemCount != len(s.Items) {
		return errors.New("invalid public research sample coverage")
	}
	limit := 10
	if source == "instagram-posts" {
		limit = 12
	}
	if len(s.Items) > limit {
		return errors.New("public research sample exceeds the documented limit")
	}
	seen := make(map[string]bool, len(s.Items))
	for _, row := range s.Items {
		if row.ID == "" || seen[row.ID] || row.SampleID != status.ID || row.Product != source ||
			!row.ObservedAt.Equal(status.ObservedAt) ||
			(row.Likes != nil && *row.Likes < 0) || (row.Comments != nil && *row.Comments < 0) {
			return errors.New("invalid public research item")
		}
		seen[row.ID] = true
	}
	return nil
}
