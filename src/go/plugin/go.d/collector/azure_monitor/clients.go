// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	azcloud "github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/monitor/query/azmetrics"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resourcegraph/armresourcegraph"
)

type resourceGraphClient interface {
	Resources(ctx context.Context, query armresourcegraph.QueryRequest, options *armresourcegraph.ClientResourcesOptions) (armresourcegraph.ClientResourcesResponse, error)
}

type metricsQueryClient interface {
	QueryResources(ctx context.Context, subscriptionID string, metricNamespace string, metricNames []string, resourceIDs azmetrics.ResourceIDList, options *azmetrics.QueryResourcesOptions) (azmetrics.QueryResourcesResponse, error)
}

type armClientOptions struct {
	Cloud azcloud.Configuration
}

func (a armClientOptions) toARM() *arm.ClientOptions {
	return &arm.ClientOptions{ClientOptions: azcore.ClientOptions{Cloud: a.Cloud}}
}

func cloudConfigFromName(name string) (azcloud.Configuration, error) {
	switch stringsLowerTrim(name) {
	case cloudPublic, "":
		return azcloud.AzurePublic, nil
	case cloudGovernment:
		return azcloud.AzureGovernment, nil
	case cloudChina:
		return azcloud.AzureChina, nil
	default:
		return azcloud.Configuration{}, fmt.Errorf("unsupported cloud %q", name)
	}
}

type managementClient struct {
	*arm.Client
	reads armReadControl
	now   func() time.Time
}

func newManagementClient(cred azcore.TokenCredential, options azcore.ClientOptions) (*managementClient, error) {
	opts := &arm.ClientOptions{
		ClientOptions:         options,
		DisableRPRegistration: true, // Reads must preserve ARM's response without registering the provider.
	}
	client, err := arm.NewClient("azure_monitor", "v1.0.0", cred, opts)
	if err != nil {
		return nil, err
	}
	return &managementClient{Client: client, now: time.Now}, nil
}

func (c *managementClient) resetReadHolds() {
	c.reads.mu.Lock()
	defer c.reads.mu.Unlock()
	clear(c.reads.holds)
}

func (c *managementClient) get(ctx context.Context, endpoint *url.URL, read armReadRequest, result any) error {
	// Leave retries to the collector so it can honor backoff across collection cycles.
	ctx = policy.WithRetryOptions(ctx, policy.RetryOptions{MaxRetries: -1})
	req, err := runtime.NewRequest(ctx, http.MethodGet, endpoint.String())
	if err != nil {
		return err
	}
	admitted, err := c.reads.admit(read, c.now())
	if err != nil {
		return err
	}
	resp, err := c.Pipeline().Do(req)
	if resp != nil {
		if resp.Body != nil {
			defer resp.Body.Close()
		}
		if resp.StatusCode == http.StatusTooManyRequests || ctx.Err() == nil {
			c.reads.receive(read, admitted, resp, c.now())
		}
	}
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return runtime.NewResponseError(resp)
	}
	if err := runtime.UnmarshalAsJSON(resp, result); err != nil {
		return err
	}
	return ctx.Err()
}
