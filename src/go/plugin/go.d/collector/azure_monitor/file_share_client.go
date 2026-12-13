// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const fileShareAPIVersion = "2025-08-01"

var storageAccountARMID = regexp.MustCompile(`^(?i:/subscriptions)/[A-Za-z0-9-]+` +
	`(?i:/resourceGroups)/([\pL\p{Nd}_.()-]{1,90})` +
	`(?i:/providers/Microsoft\.Storage/storageAccounts)/[A-Za-z0-9]{3,24}$`)

var fileShareName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type fileShareState struct {
	Deleted      bool
	SnapshotTime string
}

func (s fileShareState) live() bool {
	return !s.Deleted && s.SnapshotTime == ""
}

func (c *managementClient) fileShareHold(account resourceInfo, name string, now time.Time) armReadHold {
	return c.reads.hold(armFileShareRequest(account, name), now)
}

func (c *managementClient) listFileShares(ctx context.Context, account resourceInfo, nextLink string) ([]string, string, error) {
	endpoint, err := c.fileShareListEndpoint(account)
	if err != nil {
		return nil, "", err
	}
	if nextLink != "" {
		query, err := fileShareContinuation(endpoint, nextLink)
		if err != nil {
			return nil, "", err
		}
		endpoint.RawQuery = query
	}
	var result struct {
		Value []struct {
			Name       string
			Properties fileShareState
		}
		NextLink string
	}
	if err := c.get(ctx, endpoint, armFileShareRequest(account, ""), &result); err != nil {
		return nil, "", err
	}
	if result.Value == nil {
		return nil, "", errors.New("missing value in Azure file share list response")
	}
	if result.NextLink != "" {
		if _, err := fileShareContinuation(endpoint, result.NextLink); err != nil {
			return nil, "", err
		}
	}
	names := make([]string, 0, len(result.Value))
	for _, share := range result.Value {
		if !share.Properties.live() {
			continue
		}
		if !validFileShareName(share.Name) {
			return nil, "", errors.New("invalid name in Azure file share list response")
		}
		names = append(names, share.Name)
	}
	return names, result.NextLink, nil
}

type fileShareCapacity struct {
	usedBytes  int64
	quotaBytes int64
}

func (s fileShareCapacity) freeBytes() int64 {
	return max(0, s.quotaBytes-s.usedBytes)
}

func (c *managementClient) fileShareStats(ctx context.Context, account resourceInfo, name string) (fileShareCapacity, error) {
	if !validFileShareName(name) {
		return fileShareCapacity{}, errors.New("invalid Azure file share name")
	}
	endpoint, err := c.fileShareListEndpoint(account)
	if err != nil {
		return fileShareCapacity{}, err
	}
	endpoint.Path += "/" + name
	endpoint.RawQuery = url.Values{"api-version": {fileShareAPIVersion}, "$expand": {"stats"}}.Encode()
	var result struct {
		Properties struct {
			fileShareState
			ShareQuota      *int32
			ShareUsageBytes *int64
		}
	}
	if err := c.get(ctx, endpoint, armFileShareRequest(account, name), &result); err != nil {
		return fileShareCapacity{}, err
	}
	p := result.Properties
	if !p.live() || p.ShareQuota == nil || *p.ShareQuota <= 0 || p.ShareUsageBytes == nil || *p.ShareUsageBytes < 0 {
		return fileShareCapacity{}, errors.New("missing or invalid quota or usage in Azure file share stats response")
	}
	return fileShareCapacity{usedBytes: *p.ShareUsageBytes, quotaBytes: int64(*p.ShareQuota) << 30}, nil
}

func validFileShareName(name string) bool {
	return len(name) >= 3 && len(name) <= 63 && fileShareName.MatchString(name)
}

func (c *managementClient) fileShareListEndpoint(account resourceInfo) (*url.URL, error) {
	// Custom KQL can change the display columns. The validated ARM ID owns the request path.
	parts := storageAccountARMID.FindStringSubmatch(account.ID)
	if parts == nil || strings.HasSuffix(parts[1], ".") {
		return nil, errors.New("invalid Azure storage account ARM ID for file share request")
	}
	endpoint, err := url.Parse(c.Endpoint())
	if err != nil {
		return nil, err
	}
	accountNameStart := strings.LastIndexByte(account.ID, '/') + 1
	accountPath := account.ID[:accountNameStart] + strings.ToLower(account.ID[accountNameStart:])
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + accountPath + "/fileServices/default/shares"
	endpoint.RawPath = ""
	endpoint.RawQuery = url.Values{"api-version": {fileShareAPIVersion}}.Encode()
	return endpoint, nil
}

func fileShareContinuation(endpoint *url.URL, link string) (string, error) {
	next, err := url.Parse(link)
	if err != nil || next.Opaque != "" || next.User != nil || next.Fragment != "" || next.RawQuery == "" {
		return "", errors.New("invalid Azure file share continuation link")
	}
	next = endpoint.ResolveReference(next)
	if !strings.EqualFold(next.Scheme, endpoint.Scheme) || !strings.EqualFold(next.Host, endpoint.Host) ||
		!strings.EqualFold(next.Path, endpoint.Path) {
		return "", errors.New("Azure file share continuation link leaves the storage account list endpoint")
	}
	if _, err := url.ParseQuery(next.RawQuery); err != nil {
		return "", errors.New("invalid query in Azure file share continuation link")
	}
	// Keep Azure's continuation parameters intact while taking the URL path and authority from the client.
	return next.RawQuery, nil
}
