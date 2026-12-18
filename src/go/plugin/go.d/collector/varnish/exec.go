// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"context"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/dockerhost"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// varnishstatRunner returns the output of `varnishstat -1` for the configured Varnish instance.
type varnishstatRunner interface {
	run(ctx context.Context) ([]byte, error)
}

// ndsudoVarnishstat runs varnishstat on the host as root, through ndsudo. An empty instance name selects the default
// instance.
type ndsudoVarnishstat struct {
	*logger.Logger

	timeout      time.Duration
	instanceName string
}

// run ignores the context: ndsudo commands end at their timeout.
func (v *ndsudoVarnishstat) run(context.Context) ([]byte, error) {
	return ndexec.RunNDSudo(v.Logger, v.timeout, "varnishstat-stats", "--instanceName", v.instanceName)
}

// dockerVarnishstat runs varnishstat inside a container, through the Docker API.
type dockerVarnishstat struct {
	timeout      time.Duration
	instanceName string
	container    string
}

func (v *dockerVarnishstat) run(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()

	return dockerhost.Exec(ctx, v.container, "varnishstat", v.args()...)
}

// args gives varnishstat a second less than the timeout to find the instance (-t, in whole seconds), so that its own
// error ("Could not get hold of varnishd, is it running?") arrives instead of a timeout.
func (v *dockerVarnishstat) args() []string {
	args := []string{"-1", "-t", strconv.Itoa(max(int(v.timeout.Seconds())-1, 0))}
	if v.instanceName != "" {
		args = append(args, "-n", v.instanceName)
	}
	return args
}
