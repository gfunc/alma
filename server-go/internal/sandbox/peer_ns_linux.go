//go:build linux

package sandbox

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type peerSocketKey struct {
	remoteIP   string
	remotePort int
	localIP    string
	localPort  int
}

type peerCacheEntry struct {
	allowed bool
	until   time.Time
}

const peerCacheTTL = 1500 * time.Millisecond

var (
	selfNSOnce   sync.Once
	selfNSValue  uint64
	selfNSError  error
	peerCacheMu  sync.Mutex
	peerCacheMap = map[peerSocketKey]peerCacheEntry{}
)

func nsInodeOf(path string) (uint64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("stat %s: unexpected stat type", path)
	}
	return sys.Ino, nil
}

func selfNamespaceInode() (uint64, error) {
	selfNSOnce.Do(func() { selfNSValue, selfNSError = nsInodeOf("/proc/self/ns/pid") })
	return selfNSValue, selfNSError
}

func splitProcEndpoint(s string) (netip.Addr, int, bool) {
	ipHex, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return netip.Addr{}, 0, false
	}
	port64, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	switch len(ipHex) {
	case 8:
		v, err := strconv.ParseUint(ipHex, 16, 32)
		if err != nil {
			return netip.Addr{}, 0, false
		}
		return netip.AddrFrom4([4]byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}), int(port64), true
	case 32:
		var b [16]byte
		for i := 0; i < 4; i++ {
			v, err := strconv.ParseUint(ipHex[i*8:(i+1)*8], 16, 32)
			if err != nil {
				return netip.Addr{}, 0, false
			}
			b[i*4] = byte(v)
			b[i*4+1] = byte(v >> 8)
			b[i*4+2] = byte(v >> 16)
			b[i*4+3] = byte(v >> 24)
		}
		return netip.AddrFrom16(b).Unmap(), int(port64), true
	}
	return netip.Addr{}, 0, false
}

func findClientSocketInodes(path string, want peerSocketKey, inodes map[string]bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	remoteIP, _ := netip.ParseAddr(want.remoteIP)
	localIP, _ := netip.ParseAddr(want.localIP)
	remoteIP = remoteIP.Unmap()
	localIP = localIP.Unmap()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 || (fields[3] != "01" && fields[3] != "08") {
			continue
		}
		lip, lport, ok1 := splitProcEndpoint(fields[1])
		rip, rport, ok2 := splitProcEndpoint(fields[2])
		if !ok1 || !ok2 || fields[9] == "0" {
			continue
		}
		if lport == want.remotePort && rport == want.localPort && lip == remoteIP && rip == localIP {
			inodes[fields[9]] = true
		}
	}
}

func ownersInSameNamespace(inodes map[string]bool, selfIno uint64) (owners int, allSame bool) {
	allSame = true
	pids, err := os.Open("/proc")
	if err != nil {
		return 0, false
	}
	entries, err := pids.ReadDir(-1)
	_ = pids.Close()
	if err != nil {
		return 0, false
	}
	wanted := make(map[string]bool, len(inodes))
	for ino := range inodes {
		wanted["socket:["+ino+"]"] = true
	}
	for _, e := range entries {
		name := e.Name()
		if len(name) == 0 {
			continue
		}
		if _, err := strconv.Atoi(name); err != nil {
			continue
		}
		fdDir := "/proc/" + name + "/fd"
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		owns := false
		for _, fd := range fds {
			link, err := os.Readlink(fdDir + "/" + fd.Name())
			if err == nil && wanted[link] {
				owns = true
				break
			}
		}
		if !owns {
			continue
		}
		owners++
		nsIno, err := nsInodeOf("/proc/" + name + "/ns/pid")
		if err != nil || nsIno != selfIno {
			allSame = false
		}
	}
	return owners, allSame
}

func terminalPeerAllowed(r *http.Request) bool {
	if r == nil {
		return false
	}
	if la, ok := r.Context().Value(http.LocalAddrContextKey).(*net.UnixAddr); ok && la != nil {
		creds, ok := r.Context().Value(unixPeerKey{}).(unixPeerCreds)
		if !ok {
			return false
		}
		return unixPeerInSameNamespace(creds.pid)
	}
	if r.RemoteAddr == "" {
		return false
	}
	remoteHost, remotePortStr, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	remotePort, err := strconv.Atoi(remotePortStr)
	if err != nil || remotePort <= 0 {
		return false
	}
	remoteIP, err := netip.ParseAddr(remoteHost)
	if err != nil {
		return false
	}
	remoteIP = remoteIP.Unmap()

	localHost := ""
	localPort := 0
	if la, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && la != nil {
		if h, ps, err := net.SplitHostPort(la.String()); err == nil {
			localHost = h
			localPort, _ = strconv.Atoi(ps)
		}
	}
	if localHost == "" || localPort == 0 {
		if h, ps, err := net.SplitHostPort(r.Host); err == nil {
			localHost = h
			localPort, _ = strconv.Atoi(ps)
		}
	}
	localIP, lerr := netip.ParseAddr(localHost)
	if lerr != nil || localPort <= 0 {
		return false
	}
	localIP = localIP.Unmap()

	selfIno, err := selfNamespaceInode()
	if err != nil {
		return false
	}
	key := peerSocketKey{remoteIP: remoteIP.String(), remotePort: remotePort, localIP: localIP.String(), localPort: localPort}
	now := time.Now()
	peerCacheMu.Lock()
	if hit, ok := peerCacheMap[key]; ok && now.Before(hit.until) {
		peerCacheMu.Unlock()
		return hit.allowed
	}
	peerCacheMu.Unlock()

	inodes := map[string]bool{}
	findClientSocketInodes("/proc/net/tcp", key, inodes)
	findClientSocketInodes("/proc/net/tcp6", key, inodes)
	if len(inodes) == 0 {
		// A loopback client socket always lives in this host's /proc/net/tcp; a non-loopback peer is another machine.
		return !remoteIP.IsLoopback()
	}
	owners, allSame := ownersInSameNamespace(inodes, selfIno)
	allowed := owners > 0 && allSame
	if owners > 0 {
		peerCacheMu.Lock()
		peerCacheMap[key] = peerCacheEntry{allowed: allowed, until: now.Add(peerCacheTTL)}
		peerCacheMu.Unlock()
	}
	return allowed
}
