// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"errors"
	"os"

	"github.com/mattn/go-isatty"
	"k8s.io/client-go/kubernetes"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/k8sclient"
)

func newKubeClient() (kubernetes.Interface, error) {
	insideCluster := os.Getenv("KUBERNETES_SERVICE_HOST") != "" && os.Getenv("KUBERNETES_SERVICE_PORT") != ""
	// Outside a cluster the client uses the kubeconfig of the current user, which is meant for debugging in a terminal.
	if !insideCluster && !isatty.IsTerminal(os.Stdout.Fd()) {
		return nil, errors.New("not running inside a Kubernetes cluster")
	}
	return k8sclient.New("Netdata/kube-state")
}
