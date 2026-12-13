// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fileShareTestAccountID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/res9871/providers/Microsoft.Storage/storageAccounts/sto6217"
	fileShareTestListPath  = fileShareTestAccountID + "/fileServices/default/shares"
	fileShareTestHost      = "management.usgovcloudapi.net"
)

func TestFileShareClientListsOnlyLiveSharesAndFollowsTrustedContinuations(t *testing.T) {
	// The public ListShares example includes a nextLink with an older API version and an opaque skip token.
	const firstQuery = "api-version=2022-09-01&$maxpagesize=2&$skipToken=/sto6217/share5103%2B%3D"
	firstLink := "https://" + fileShareTestHost + strings.ToUpper(fileShareTestListPath) + "?" + firstQuery
	const secondLink = "?$skipToken=last%2B&api-version=2025-08-01"
	var calls []string
	client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.Method+" "+req.URL.String())
		switch req.URL.Query().Get("$skipToken") {
		case "/sto6217/share5103+=":
			return azureTestResponse(req, http.StatusOK, map[string]any{
				"value":    json.RawMessage(`[{"name":"share1644"}]`),
				"nextLink": secondLink,
			})
		case "last+":
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		default:
			return azureTestResponse(req, http.StatusOK, map[string]any{
				"value": json.RawMessage(`[
					{"name":"share4052", "properties":{"shareQuota":1024}},
					{"name":"share4052", "properties":{"snapshotTime":"2020-10-26T05:48:07Z"}},
					{"name":"deleted-share", "properties":{"deleted":true}},
					{"name":"another-share", "properties":{"deleted":false}}
				]`),
				"nextLink": firstLink,
			})
		}
	})
	account := resourceInfo{
		ID:            strings.Replace(fileShareTestAccountID, "/sto6217", "/STO6217", 1),
		Name:          "projectedalias",
		ResourceGroup: "reporting-group",
	}
	names, next, err := client.listFileShares(t.Context(), account, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"share4052", "another-share"}, names)
	assert.Equal(t, firstLink, next)
	names, next, err = client.listFileShares(t.Context(), account, next)
	require.NoError(t, err)
	assert.Equal(t, []string{"share1644"}, names)
	assert.Equal(t, secondLink, next)
	names, next, err = client.listFileShares(t.Context(), account, next)
	require.NoError(t, err)
	assert.Empty(t, names)
	assert.Empty(t, next)
	const listRequest = "GET https://" + fileShareTestHost + fileShareTestListPath
	assert.Equal(t, []string{listRequest + "?api-version=2025-08-01", listRequest + "?" + firstQuery, listRequest + secondLink}, calls)
}

func TestFileShareClientRejectsUntrustedContinuations(t *testing.T) {
	const endpoint = "https://" + fileShareTestHost
	const query = "?api-version=2025-08-01&$skipToken=untrusted"
	for name, link := range map[string]string{
		"foreign host":       "https://management.azure.com" + fileShareTestListPath + query,
		"different port":     endpoint + ":8443" + fileShareTestListPath + query,
		"different scheme":   "http://" + fileShareTestHost + fileShareTestListPath + query,
		"different account":  endpoint + strings.Replace(fileShareTestListPath, "/sto6217/", "/sto1590/", 1) + query,
		"different scope":    endpoint + strings.Replace(fileShareTestListPath, "res9871", "res9290", 1) + query,
		"different resource": endpoint + fileShareTestListPath + "/share1634" + query,
		"credentials":        "https://user@" + fileShareTestHost + fileShareTestListPath + query,
		"fragment":           endpoint + fileShareTestListPath + query + "#fragment",
		"missing query":      endpoint + fileShareTestListPath,
		"malformed query":    endpoint + fileShareTestListPath + "?$skipToken=%xy",
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
				calls++
				return azureTestResponse(req, http.StatusOK, map[string]any{
					"value":    json.RawMessage(`[{"name":"share1634"}]`),
					"nextLink": link,
				})
			})
			account := resourceInfo{ID: fileShareTestAccountID}
			names, next, err := client.listFileShares(t.Context(), account, "")
			require.Error(t, err)
			assert.Empty(t, names)
			assert.Empty(t, next)
			_, _, err = client.listFileShares(t.Context(), account, link)
			require.Error(t, err)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestFileShareClientRejectsUnsafeAccountIDsAndShareNames(t *testing.T) {
	calls := 0
	client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
		calls++
		return azureTestResponse(req, http.StatusBadRequest, nil)
	})
	for name, id := range map[string]string{
		"different provider": strings.Replace(fileShareTestAccountID, "Microsoft.Storage", "Microsoft.Insights", 1),
		"wrong hierarchy":    fileShareTestListPath,
		"empty segment":      strings.Replace(fileShareTestAccountID, "/providers/", "//providers/", 1),
		"traversal":          strings.Replace(fileShareTestAccountID, "res9871", "..", 1),
		"double escaping":    strings.Replace(fileShareTestAccountID, "res9871", "%252f", 1),
		"authority":          "https://" + fileShareTestHost + fileShareTestAccountID,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := client.listFileShares(t.Context(), resourceInfo{ID: id}, "")
			require.Error(t, err)
		})
	}
	for _, name := range []string{"../other", "a%2fb", "a?b", "share--name", "ShareName", "ab", strings.Repeat("a", 64)} {
		t.Run(name, func(t *testing.T) {
			_, err := client.fileShareStats(t.Context(), resourceInfo{ID: fileShareTestAccountID}, name)
			require.Error(t, err)
		})
	}
	assert.Zero(t, calls, "invalid identity reached the transport")
}

func TestFileShareClientRejectsMalformedInventory(t *testing.T) {
	for name, body := range map[string]string{
		"missing array":   `{}`,
		"null array":      `{"value":null}`,
		"missing name":    `{"value":[{"name":"share4052"},{}]}`,
		"invalid name":    `{"value":[{"name":"share4052"},{"name":"../another"}]}`,
		"wrong type":      `{"value":[{"name":123}]}`,
		"wrong link type": `{"value":[],"nextLink":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
				return azureTestResponse(req, http.StatusOK, json.RawMessage(body))
			})
			names, next, err := client.listFileShares(t.Context(), resourceInfo{ID: fileShareTestAccountID}, "")
			require.Error(t, err)
			assert.Empty(t, names)
			assert.Empty(t, next)
		})
	}
}

func TestFileShareClientGetsCapacityWithStats(t *testing.T) {
	for name, tc := range map[string]struct {
		properties string
		want       fileShareCapacity
		invalid    bool
	}{
		// Microsoft.Storage v2025-08-01 GetShareStats returns 1,024 GiB quota and 652,945 bytes used.
		"published stats example": {properties: `{"shareQuota":1024,"shareUsageBytes":652945}`, want: fileShareCapacity{usedBytes: 652945, quotaBytes: 1 << 40}},
		"empty share":             {properties: `{"shareQuota":100,"shareUsageBytes":0}`, want: fileShareCapacity{quotaBytes: 100 << 30}},
		"over quota":              {properties: `{"shareQuota":1,"shareUsageBytes":9223372036854775807}`, want: fileShareCapacity{usedBytes: 1<<63 - 1, quotaBytes: 1 << 30}},
		"missing properties":      {properties: `null`, invalid: true},
		"missing quota":           {properties: `{"shareUsageBytes":1000}`, invalid: true},
		"missing usage":           {properties: `{"shareQuota":100}`, invalid: true},
		"null usage":              {properties: `{"shareQuota":100,"shareUsageBytes":null}`, invalid: true},
		"zero quota":              {properties: `{"shareQuota":0,"shareUsageBytes":0}`, invalid: true},
		"negative quota":          {properties: `{"shareQuota":-1,"shareUsageBytes":0}`, invalid: true},
		"negative usage":          {properties: `{"shareQuota":5,"shareUsageBytes":-1}`, invalid: true},
		"noninteger quota":        {properties: `{"shareQuota":1.5,"shareUsageBytes":0}`, invalid: true},
		"out of range quota":      {properties: `{"shareQuota":2147483648,"shareUsageBytes":0}`, invalid: true},
		"out of range usage":      {properties: `{"shareQuota":1,"shareUsageBytes":9223372036854775808}`, invalid: true},
		"string usage":            {properties: `{"shareQuota":1,"shareUsageBytes":"0"}`, invalid: true},
		"deleted share":           {properties: `{"shareQuota":1,"shareUsageBytes":0,"deleted":true}`, invalid: true},
		"snapshot":                {properties: `{"shareQuota":1,"shareUsageBytes":0,"snapshotTime":"2020-10-26"}`, invalid: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
				assert.Equal(t, http.MethodGet, req.Method)
				assert.Equal(t, fileShareTestHost, req.URL.Host)
				assert.Equal(t, fileShareTestListPath+"/share1634", req.URL.Path)
				assert.Equal(t, url.Values{"api-version": {"2025-08-01"}, "$expand": {"stats"}}, req.URL.Query())
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":`+tc.properties+`}`))
			})
			value, err := client.fileShareStats(t.Context(), resourceInfo{ID: fileShareTestAccountID}, "share1634")
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, value)
		})
	}
}

func TestFileShareClientPreservesServiceErrorsWithoutRetryOrRegistration(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		code   string
	}{
		"forbidden":             {status: http.StatusForbidden, code: "AuthorizationFailed"},
		"not found":             {status: http.StatusNotFound, code: "ShareNotFound"},
		"throttled":             {status: http.StatusTooManyRequests, code: "TooManyRequests"},
		"provider unregistered": {status: http.StatusConflict, code: "MissingSubscriptionRegistration"},
	} {
		t.Run(name, func(t *testing.T) {
			const retryAfter = "120"
			var calls []string
			client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.Method)
				resp, err := azureTestResponse(req, tc.status, map[string]any{"error": map[string]string{"code": tc.code}})
				require.NoError(t, err)
				resp.Header.Set("Retry-After", retryAfter)
				return resp, nil
			})
			_, err := client.fileShareStats(t.Context(), resourceInfo{ID: fileShareTestAccountID}, "share1634")
			var response *azcore.ResponseError
			require.ErrorAs(t, err, &response)
			assert.Equal(t, tc.status, response.StatusCode)
			assert.Equal(t, tc.code, response.ErrorCode)
			assert.Equal(t, retryAfter, response.RawResponse.Header.Get("Retry-After"))
			assert.Equal(t, []string{http.MethodGet}, calls)
		})
	}
}

func newWireFileShareClient(t *testing.T, transport azureTestTransport) *managementClient {
	t.Helper()
	client, err := newManagementClient(new(fake.TokenCredential), azcore.ClientOptions{
		Cloud:     cloud.AzureGovernment,
		Transport: transport,
	})
	require.NoError(t, err)
	return client
}
