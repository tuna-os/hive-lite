package proxy

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// procNetTCPPath / procNetTCP6Path are the kernel socket tables scanned for UID
// attribution. Vars (not consts) so tests can redirect them at temp files.
var (
	procNetTCPPath  = "/proc/net/tcp"
	procNetTCP6Path = "/proc/net/tcp6"
)

// LookupUIDByLocalPort returns the UID of the process owning the socket bound to
// the given local port, checking BOTH /proc/net/tcp (IPv4) and /proc/net/tcp6
// (IPv6). Returns -1 if no match is found.
//
// It must not decide who a caller is: a port number does not name a socket.
// Use LookupUIDByPeer for that.
//
// Both tables must be scanned: an agent connecting to a "127.0.0.1"/"localhost"
// proxy can land its socket in the IPv6 table (as ::1 or an IPv4-mapped ::ffff:
// address), so an IPv4-only lookup silently misses those connections and returns
// no UID — which the proxy treats as an unidentified agent (advisory mode),
// wrongly blocking a write-capable agent's GitHub API calls (e.g. POST /pulls).
func LookupUIDByLocalPort(port int) (int, error) {
	uid, err := lookupUIDByLocalPortFrom(procNetTCPPath, port)
	if err == nil {
		return uid, nil
	}
	// Fall back to the IPv6 table — the socket may be there instead.
	uid6, err6 := lookupUIDByLocalPortFrom(procNetTCP6Path, port)
	if err6 == nil {
		return uid6, nil
	}
	// Neither table had it; return the original (IPv4) error for context.
	return -1, err
}

func lookupUIDByLocalPortFrom(path string, port int) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	hexPort := fmt.Sprintf("%04X", port)
	scanner := bufio.NewScanner(f)

	// Skip header line.
	if !scanner.Scan() {
		return -1, fmt.Errorf("empty %s", path)
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}

		// fields[1] is "hex_ip:hex_port"
		localAddr := fields[1]
		colonIdx := strings.LastIndex(localAddr, ":")
		if colonIdx < 0 {
			continue
		}
		localPort := localAddr[colonIdx+1:]
		if !strings.EqualFold(localPort, hexPort) {
			continue
		}

		uid, err := strconv.Atoi(fields[7])
		if err != nil {
			continue
		}
		return uid, nil
	}

	return -1, fmt.Errorf("no socket found for local port %d", port)
}

// procNetListenState is the st column of a listening socket.
const procNetListenState = "0A"

// LookupUIDByPeer returns the UID that owns the connected local socket whose
// local address AND port are peer's, from /proc/net/tcp and /proc/net/tcp6.
// peer is the remote address of an accepted connection.
//
// The port alone does not name a socket. A port number is unique only per
// local address, and a client chooses both: a process that binds 127.0.0.2:P,
// or the pod's own address with port P, and then connects, shares the port
// number with every socket that has port P on another address. Listening
// sockets come first in the table, so a match on the port alone names the
// owner of a listener on 127.0.0.1:P and not the caller. The caller's row is
// the one whose local address is the peer's address too.
//
// It fails when no such socket exists, and when sockets of more than one
// owner have that address and port (the kernel lets connected sockets share
// them while their destinations differ): the owner is then not known, and
// every caller treats an error as an unidentified peer.
func LookupUIDByPeer(peer netip.AddrPort) (int, error) {
	uids, err := LookupUIDsByPeer(peer)
	if err != nil {
		return -1, err
	}
	if len(uids) != 1 {
		return -1, fmt.Errorf("local socket %s has %d owners", peer, len(uids))
	}
	return uids[0], nil
}

// LookupUIDsByPeer returns every distinct UID that owns a connected local
// socket with peer's address and port, in table order. One UID is the normal
// answer; see LookupUIDByPeer for when there are more. A check that refuses
// some owners uses this, so that a second owner cannot hide the first.
func LookupUIDsByPeer(peer netip.AddrPort) ([]int, error) {
	if !peer.IsValid() || peer.Port() == 0 {
		return nil, fmt.Errorf("peer address %q has no usable address and port", peer.String())
	}
	want := netip.AddrPortFrom(peer.Addr().Unmap().WithZone(""), peer.Port())
	var uids []int
	var firstErr error
	for _, path := range []string{procNetTCPPath, procNetTCP6Path} {
		found, err := peerSocketUIDsFrom(path, want)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, uid := range found {
			if !containsUID(uids, uid) {
				uids = append(uids, uid)
			}
		}
	}
	if len(uids) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, fmt.Errorf("no connected socket found for local address %s", want)
	}
	return uids, nil
}

func containsUID(uids []int, uid int) bool {
	for _, u := range uids {
		if u == uid {
			return true
		}
	}
	return false
}

// peerSocketUIDsFrom returns the owner of every connected socket in the table
// at path whose local address and port equal want.
func peerSocketUIDsFrom(path string, want netip.AddrPort) ([]int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	// Skip header line.
	if !scanner.Scan() {
		return nil, fmt.Errorf("empty %s", path)
	}
	var uids []int
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 8 || fields[3] == procNetListenState {
			continue
		}
		local, ok := parseProcNetEndpoint(fields[1])
		if !ok || local != want {
			continue
		}
		uid, err := strconv.Atoi(fields[7])
		if err != nil {
			continue
		}
		uids = append(uids, uid)
	}
	return uids, nil
}

// parseProcNetEndpoint reads a "hex_ip:hex_port" column. The kernel prints the
// address as its 32-bit words in host byte order (%08X), one word for IPv4
// and four for IPv6, so each word goes back into bytes in host order. An
// IPv4-mapped IPv6 address is returned as the IPv4 address.
func parseProcNetEndpoint(s string) (netip.AddrPort, bool) {
	colon := strings.LastIndex(s, ":")
	if colon < 0 {
		return netip.AddrPort{}, false
	}
	hexIP, hexPort := s[:colon], s[colon+1:]
	port, err := strconv.ParseUint(hexPort, 16, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	const wordHexLen = 8
	if len(hexIP) != wordHexLen && len(hexIP) != 4*wordHexLen {
		return netip.AddrPort{}, false
	}
	raw := make([]byte, len(hexIP)/2)
	for i := 0; i < len(hexIP); i += wordHexLen {
		word, err := strconv.ParseUint(hexIP[i:i+wordHexLen], 16, 32)
		if err != nil {
			return netip.AddrPort{}, false
		}
		binary.NativeEndian.PutUint32(raw[i/2:], uint32(word))
	}
	addr, ok := netip.AddrFromSlice(raw)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr.Unmap(), uint16(port)), true
}
