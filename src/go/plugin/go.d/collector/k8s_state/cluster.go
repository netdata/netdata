// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// clusterIdentity is attached to every chart as labels. Unknown values stay empty.
type clusterIdentity struct {
	id   string // UID of the kube-system namespace
	name string // only known in GKE
}

// labels returns the labels of one object together with the labels of the cluster.
func (c *Collector) labels(object ...metrix.Label) metrix.LabelSet {
	return c.metrics.meter.LabelSet(slices.Concat(object, []metrix.Label{
		{Key: "k8s_cluster_id", Value: c.cluster.id},
		{Key: "k8s_cluster_name", Value: c.cluster.name},
	})...)
}

func (c *Collector) identifyCluster(ctx context.Context) clusterIdentity {
	var cluster clusterIdentity

	ns, err := c.client.CoreV1().Namespaces().Get(ctx, metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		c.Warningf("the 'k8s_cluster_id' label is empty: cannot get the %s namespace: %v", metav1.NamespaceSystem, err)
	} else {
		cluster.id = string(ns.UID)
	}

	cluster.name, err = getGKEClusterName(ctx, c.gkeMetadata)
	if err != nil {
		c.Debugf("cannot get the GKE cluster name: %v", err)
	}

	return cluster
}

func getGKEClusterName(ctx context.Context, client *http.Client) (string, error) {
	project, err := getGKEMetadata(ctx, client, "project/project-id")
	if err != nil {
		return "", err
	}
	location, err := getGKEMetadata(ctx, client, "instance/attributes/cluster-location")
	if err != nil {
		return "", err
	}
	name, err := getGKEMetadata(ctx, client, "instance/attributes/cluster-name")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("gke_%s_%s_%s", project, location, name), nil
}

func getGKEMetadata(ctx context.Context, client *http.Client, path string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://metadata/computeMetadata/v1/"+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	var value string
	err = web.DoHTTP(client).Request(req, func(body io.Reader) error {
		data, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return errors.New("empty response")
		}
		value = string(data)
		return nil
	})
	return value, err
}
