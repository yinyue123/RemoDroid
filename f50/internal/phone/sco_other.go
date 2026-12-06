//go:build !linux

package phone

import "fmt"

func openSCOSocket(mac string) (int, error) {
	return -1, fmt.Errorf("SCO sockets are only supported on Linux")
}
