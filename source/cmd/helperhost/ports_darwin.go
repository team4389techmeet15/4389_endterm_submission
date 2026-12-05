//go:build darwin

package main

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <netinet/in.h>

// This C code calls only libproc.

// al_tcp_listener reads socket fd of process pid. It returns 1 and sets addr
// (4 or 16 bytes, v6 says which) and the local port when the socket is a TCP
// socket in LISTEN, 0 when it is another socket, and -1 with errno set when
// libproc cannot read it.
static int al_tcp_listener(int pid, int fd, unsigned char addr[16], int *v6, int *port) {
	struct socket_fdinfo si;
	if (proc_pidfdinfo(pid, fd, PROC_PIDFDSOCKETINFO, &si, sizeof si) != (int)sizeof si) {
		return -1;
	}
	if (si.psi.soi_kind != SOCKINFO_TCP || si.psi.soi_proto.pri_tcp.tcpsi_state != TSI_S_LISTEN) {
		return 0;
	}
	const struct in_sockinfo *in = &si.psi.soi_proto.pri_tcp.tcpsi_ini;
	const unsigned char *src;
	int n;
	if (in->insi_vflag & INI_IPV6) {
		*v6 = 1;
		src = (const unsigned char *)&in->insi_laddr.ina_6;
		n = 16;
	} else if (in->insi_vflag & INI_IPV4) {
		*v6 = 0;
		src = (const unsigned char *)&in->insi_laddr.ina_46.i46a_addr4;
		n = 4;
	} else {
		return 0;
	}
	for (int i = 0; i < n; i++) {
		addr[i] = src[i];
	}
	*port = ntohs((unsigned short)in->insi_lport);
	return 1;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"unsafe"
)

// pickPort returns a loopback port that was free a moment ago. The child
// that gets it must still prove it owns it (ownsListener).
func pickPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// ownsListener reports whether process pid holds a TCP socket in LISTEN on
// 127.0.0.1:port.
func ownsListener(pid, port int) (bool, error) {
	ls, err := tcpListeners(pid)
	if err != nil {
		return false, err
	}
	return slices.Contains(ls, netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port))), nil
}

// openListeners returns every TCP listener of process pid that is not on
// 127.0.0.1 or ::1. Seatbelt cannot limit the address a service binds, so
// the host checks it.
func openListeners(pid int) ([]netip.AddrPort, error) {
	ls, err := tcpListeners(pid)
	if err != nil {
		return nil, err
	}
	var open []netip.AddrPort
	for _, l := range ls {
		if a := l.Addr(); a != netip.AddrFrom4([4]byte{127, 0, 0, 1}) && a != netip.IPv6Loopback() {
			open = append(open, l)
		}
	}
	return open, nil
}

// tcpListeners returns the local address of each TCP socket in LISTEN that
// process pid holds. A v4-mapped IPv6 address comes back as IPv4.
func tcpListeners(pid int) ([]netip.AddrPort, error) {
	fds, err := socketFDs(pid)
	if err != nil {
		return nil, err
	}
	var out []netip.AddrPort
	for _, fd := range fds {
		var raw [16]C.uchar
		var v6, port C.int
		ok, err := C.al_tcp_listener(C.int(pid), C.int(fd), &raw[0], &v6, &port)
		switch {
		case ok == 1:
			var b [16]byte
			for i := range b {
				b[i] = byte(raw[i])
			}
			addr := netip.AddrFrom4([4]byte(b[:4]))
			if v6 == 1 {
				addr = netip.AddrFrom16(b).Unmap()
			}
			out = append(out, netip.AddrPortFrom(addr, uint16(port)))
		case ok == 0:
		case errors.Is(err, syscall.EBADF):
			// The descriptor closed after the list was read.
		default:
			return nil, fmt.Errorf("read socket %d of process %d: %v", fd, pid, err)
		}
	}
	return out, nil
}

// socketFDs lists the socket descriptors of process pid.
func socketFDs(pid int) ([]C.int32_t, error) {
	size := C.int(unsafe.Sizeof(C.struct_proc_fdinfo{}))
	n, err := C.proc_pidinfo(C.int(pid), C.PROC_PIDLISTFDS, 0, nil, 0)
	if n <= 0 {
		return nil, fmt.Errorf("list the descriptors of process %d: %v", pid, err)
	}
	// Room for descriptors opened between the two calls.
	buf := make([]C.struct_proc_fdinfo, n/size+32)
	n, err = C.proc_pidinfo(C.int(pid), C.PROC_PIDLISTFDS, 0, unsafe.Pointer(&buf[0]), C.int(len(buf))*size)
	if n <= 0 {
		return nil, fmt.Errorf("list the descriptors of process %d: %v", pid, err)
	}
	var fds []C.int32_t
	for _, fi := range buf[:n/size] {
		if fi.proc_fdtype == C.PROX_FDTYPE_SOCKET {
			fds = append(fds, fi.proc_fd)
		}
	}
	return fds, nil
}
