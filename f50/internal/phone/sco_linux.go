//go:build linux

package phone

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// openSCOSocket connects a Bluetooth SCO SEQPACKET socket (8kHz 16-bit LE CVSD)
// to the given remote device MAC address using non-blocking connect + epoll so Go's
// SIGURG preemption signals never abort the SCO handshake with EINTR.
func openSCOSocket(mac string) (int, error) {
	addr, err := parseSCOBDAddr(mac)
	if err != nil {
		return -1, err
	}
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_SEQPACKET|syscall.SOCK_NONBLOCK, btprotoSCO)
	if err != nil {
		return -1, fmt.Errorf("SCO socket: %w", err)
	}

	sa := sockaddrSCO{Family: afBluetooth, BDAddr: addr}
	_, _, errno := syscall.Syscall(
		syscall.SYS_CONNECT,
		uintptr(fd),
		uintptr(unsafe.Pointer(&sa)),
		unsafe.Sizeof(sa),
	)
	if errno != 0 && errno != syscall.EINPROGRESS {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("SCO connect %s: %w", mac, errno)
	}

	if errno == syscall.EINPROGRESS {
		epfd, eerr := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
		if eerr != nil {
			_ = syscall.Close(fd)
			return -1, fmt.Errorf("SCO epoll create: %w", eerr)
		}
		ev := syscall.EpollEvent{Events: syscall.EPOLLOUT | syscall.EPOLLERR | syscall.EPOLLHUP, Fd: int32(fd)}
		if eerr := syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &ev); eerr != nil {
			_ = syscall.Close(epfd)
			_ = syscall.Close(fd)
			return -1, fmt.Errorf("SCO epoll add: %w", eerr)
		}
		events := make([]syscall.EpollEvent, 1)
		deadline := time.Now().Add(5 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			rem := int(time.Until(deadline).Milliseconds())
			if rem < 10 {
				rem = 10
			}
			n, werr := syscall.EpollWait(epfd, events, rem)
			if werr == syscall.EINTR {
				continue
			}
			if werr != nil {
				_ = syscall.Close(epfd)
				_ = syscall.Close(fd)
				return -1, fmt.Errorf("SCO epoll wait: %w", werr)
			}
			if n > 0 {
				ready = true
				break
			}
		}
		_ = syscall.Close(epfd)
		if !ready {
			_ = syscall.Close(fd)
			return -1, fmt.Errorf("SCO connect %s: timeout", mac)
		}
		soErr, gerr := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ERROR)
		if gerr != nil {
			_ = syscall.Close(fd)
			return -1, fmt.Errorf("SCO getsockopt: %w", gerr)
		}
		if soErr != 0 {
			_ = syscall.Close(fd)
			return -1, fmt.Errorf("SCO connect %s: %w", mac, syscall.Errno(soErr))
		}
	}

	_ = syscall.SetNonblock(fd, false)
	tv := syscall.Timeval{Sec: 0, Usec: 300000}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	return fd, nil
}
