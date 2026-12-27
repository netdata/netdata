// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// listenReserved opens a port that only privileged processes can open. The
// executable file grants the capability as permitted only, so that the plugin
// also starts where the capability is not allowed. It becomes effective here, on
// one thread that ends with this call.
func listenReserved(network, address string) (net.Listener, error) {
	type opened struct {
		listener net.Listener
		err      error
	}
	done := make(chan opened)
	go func() {
		// Never unlocked, so the thread ends with the goroutine.
		runtime.LockOSThread()
		capabilityErr := raiseBindService()
		// Try without the capability, too. A host can open all ports to everybody.
		listener, err := net.Listen(network, address)
		if errors.Is(err, os.ErrPermission) && capabilityErr != nil {
			err = fmt.Errorf("%w: %w", capabilityErr, err)
		}
		done <- opened{
			listener: listener,
			err:      err,
		}
	}()
	result := <-done
	return result.listener, result.err
}

var errNoBindService = errors.New("java.plugin lacks the capability CAP_NET_BIND_SERVICE, " +
	"grant it with 'setcap cap_net_bind_service=p' on the java.plugin file and restart Netdata")

// raiseBindService affects only the calling thread. It returns errNoBindService
// when the process may not use the capability.
func raiseBindService() error {
	header := unix.CapUserHeader{
		Version: unix.LINUX_CAPABILITY_VERSION_3,
	}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		return err
	}
	if capabilities[0].Permitted&(1<<unix.CAP_NET_BIND_SERVICE) == 0 {
		return errNoBindService
	}
	capabilities[0].Effective |= 1 << unix.CAP_NET_BIND_SERVICE
	return unix.Capset(&header, &capabilities[0])
}
