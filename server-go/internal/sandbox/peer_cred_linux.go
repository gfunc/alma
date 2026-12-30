//go:build linux

package sandbox

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

type unixPeerKey struct{}

type unixPeerCreds struct {
	pid int
}

func ConnContext(ctx context.Context, c net.Conn) context.Context {
	uconn, ok := c.(*net.UnixConn)
	if !ok || uconn == nil {
		return ctx
	}
	raw, err := uconn.SyscallConn()
	if err != nil {
		return ctx
	}
	var cred *syscall.Ucred
	if err := raw.Control(func(fd uintptr) {
		uc, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err == nil {
			cred = uc
		}
	}); err != nil || cred == nil || cred.Pid <= 0 {
		return ctx
	}
	return context.WithValue(ctx, unixPeerKey{}, unixPeerCreds{pid: int(cred.Pid)})
}

func unixPeerInSameNamespace(pid int) bool {
	if pid <= 0 {
		return false
	}
	selfIno, err1 := selfNamespaceInode()
	ino, err2 := nsInodeOf(fmt.Sprintf("/proc/%d/ns/pid", pid))
	if err1 == nil && err2 == nil {
		return ino == selfIno
	}
	// Non-dumpable peers (sshd) deny ns/pid under yama; kernel NSpid still lists any nested PID namespaces.
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	statusPid, peerDepth, ok := parseStatusPidAndNSpidCount(b)
	if !ok || statusPid != pid {
		return false
	}
	selfDepth, err := selfNSpidFieldCount()
	if err != nil {
		return false
	}
	return peerDepth == selfDepth
}

func parseStatusPidAndNSpidCount(b []byte) (pid int, nspidCount int, ok bool) {
	pidFound, nspidFound := false, false
	for _, ln := range strings.Split(string(b), "\n") {
		if v, found := strings.CutPrefix(ln, "Pid:"); found {
			fields := strings.Fields(v)
			if len(fields) != 1 {
				return 0, 0, false
			}
			n, err := strconv.Atoi(fields[0])
			if err != nil || n <= 0 {
				return 0, 0, false
			}
			pid = n
			pidFound = true
		} else if v, found := strings.CutPrefix(ln, "NSpid:"); found {
			fields := strings.Fields(v)
			if len(fields) == 0 {
				return 0, 0, false
			}
			for _, f := range fields {
				n, err := strconv.Atoi(f)
				if err != nil || n <= 0 {
					return 0, 0, false
				}
			}
			nspidCount = len(fields)
			nspidFound = true
		}
	}
	if !pidFound || !nspidFound {
		return 0, 0, false
	}
	return pid, nspidCount, true
}

var (
	selfNSpidOnce  sync.Once
	selfNSpidValue int
	selfNSpidErr   error
)

func selfNSpidFieldCount() (int, error) {
	selfNSpidOnce.Do(func() {
		b, err := os.ReadFile("/proc/self/status")
		if err != nil {
			selfNSpidErr = err
			return
		}
		_, n, ok := parseStatusPidAndNSpidCount(b)
		if !ok {
			selfNSpidErr = fmt.Errorf("missing Pid or NSpid in /proc/self/status")
			return
		}
		selfNSpidValue = n
	})
	return selfNSpidValue, selfNSpidErr
}
