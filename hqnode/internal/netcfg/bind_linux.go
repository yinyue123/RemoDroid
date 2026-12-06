//go:build linux

package netcfg

import (
	"syscall"
)

func bindControl(iface string) func(network, address string, c syscall.RawConn) error {
	if iface == "" {
		return nil
	}
	return func(network, address string, c syscall.RawConn) error {
		var bindErr error
		err := c.Control(func(fd uintptr) {
			bindErr = syscall.BindToDevice(int(fd), iface)
		})
		if err != nil {
			return err
		}
		// Ignore EPERM if running without CAP_NET_RAW; LocalAddr fallback still binds to the interface IP.
		if bindErr == syscall.EPERM || bindErr == syscall.EACCES {
			return nil
		}
		return bindErr
	}
}
