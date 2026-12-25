// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)

	collecttest.TestConfigurationSerialize(t, &Collector{}, configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		clientErr error
	}{
		"client created":     {},
		"client not created": {clientErr: errors.New("no kubeconfig")},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(), test.clientErr }

			assert.ErrorIs(t, c.Init(t.Context()), test.clientErr)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		versionErr error
	}{
		"API server answers":         {},
		"API server does not answer": {versionErr: errors.New("connection refused")},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientset()
			client.PrependReactor("get", "version", func(k8stesting.Action) (bool, runtime.Object, error) {
				return test.versionErr != nil, nil, test.versionErr
			})
			c := newTestCollector(t, client)

			assert.ErrorIs(t, c.Check(t.Context()), test.versionErr)
		})
	}
}

func TestCollector_Run_WaitsForEveryResource(t *testing.T) {
	for _, resource := range []string{"nodes", "pods", "deployments", "cronjobs", "jobs", "persistentvolumeclaims"} {
		t.Run(resource, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewClientset(newNode("worker"), newPod("web", "worker", corev1.PodRunning))
				allowPVCs(client, "list", "watch")
				var granted atomic.Bool
				forbid(client, resource, func() bool { return !granted.Load() })
				var log bytes.Buffer
				c := newTestCollector(t, client)
				c.Logger = logger.NewWithWriter(&log)
				startCollector(t, c)

				assert.Empty(t, collectSeries(t, c))
				assert.Contains(t, log.String(), "cannot watch "+resource)

				granted.Store(true)
				time.Sleep(time.Minute) // the informer retries with a growing delay
				synctest.Wait()

				assert.NotEmpty(t, collectSeries(t, c))
			})
		})
	}
}

func newTestCollector(t *testing.T, client kubernetes.Interface) *Collector {
	t.Helper()
	c := New()
	c.newKubeClient = func() (kubernetes.Interface, error) { return client, nil }
	c.gkeMetadata = &http.Client{
		Transport: roundTripFunc(func(*http.Request) *http.Response {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       http.NoBody,
			}
		}),
	}
	require.NoError(t, c.Init(t.Context()))
	return c
}

func runCollector(t *testing.T, client kubernetes.Interface) *Collector {
	t.Helper()
	c := newTestCollector(t, client)
	startCollector(t, c)
	return c
}

// startCollector runs the collector until the test ends. The caller runs in a synctest bubble, so the collector has
// received everything the API server sends when this function returns.
func startCollector(t *testing.T, c *Collector) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	isReady := false
	stopped := make(chan error, 1)
	go func() { stopped <- c.Run(ctx, func() { isReady = true }) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-stopped)
		c.Cleanup(context.Background())
	})
	synctest.Wait()
	require.True(t, isReady)
}
