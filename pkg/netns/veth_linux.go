//go:build linux

package netns

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// DefaultProxyPodIP is the link-local IPv4 address assigned to the Pod-side
	// end of the point-to-point /30 veth pair (where the unsandboxed proxy
	// sidecar listens, e.g. 169.254.200.1:9728).
	DefaultProxyPodIP = "169.254.200.1"

	// DefaultProxySandboxIP is the link-local IPv4 address assigned to the
	// Kata-side end (eth0) inside the isolated netns. No default route is
	// installed, so the Kata microVM can reach ONLY DefaultProxyPodIP.
	DefaultProxySandboxIP = "169.254.200.2"

	// DefaultProxyPrefixLen is the /30 subnet mask for the point-to-point link.
	DefaultProxyPrefixLen = 30

	// DefaultSandboxIfName is the interface name inside the isolated Kata netns.
	DefaultSandboxIfName = "eth0"

	vethInfoPeer = 1 // VETH_INFO_PEER from <linux/veth.h>
)

// PodIfName derives a short, Linux-safe (<= 15 bytes) veth interface name for
// the Pod-side end of a sandboxed container's point-to-point proxy link.
func PodIfName(shortID string) string {
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	if shortID == "" {
		shortID = "0"
	}
	return "mxp" + shortID
}

// AttachProxyVeth wires a point-to-point /30 veth pair between the parent Pod's
// network namespace (podNSPath) and the isolated Kata container network
// namespace (isolatedNSPath):
//   - Pod netns:      podIfName = 169.254.200.1/30 (UP)
//   - Isolated netns: eth0      = 169.254.200.2/30 (UP, no default route)
//
// Because no default route is installed in isolatedNSPath, the Kata microVM
// remains completely isolated from the cluster, metadata server, and internet,
// and can only reach listeners bound to 169.254.200.1 inside the parent Pod.
func AttachProxyVeth(podNSPath, isolatedNSPath, podIfName string) error {
	if podNSPath == "" {
		return fmt.Errorf("pod netns path is empty")
	}
	if isolatedNSPath == "" {
		return fmt.Errorf("isolated netns path is empty")
	}
	if podIfName == "" || len(podIfName) >= unix.IFNAMSIZ {
		return fmt.Errorf("invalid pod veth interface name %q", podIfName)
	}

	podIP := net.ParseIP(DefaultProxyPodIP).To4()
	sandboxIP := net.ParseIP(DefaultProxySandboxIP).To4()

	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		origNS, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			errCh <- fmt.Errorf("open original netns: %w", err)
			return
		}
		defer func() {
			_ = unix.Setns(origNS, unix.CLONE_NEWNET)
			_ = unix.Close(origNS)
		}()

		podNS, err := unix.Open(podNSPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			errCh <- fmt.Errorf("open pod netns %s: %w", podNSPath, err)
			return
		}
		defer unix.Close(podNS)

		isoNS, err := unix.Open(isolatedNSPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			errCh <- fmt.Errorf("open isolated netns %s: %w", isolatedNSPath, err)
			return
		}
		defer unix.Close(isoNS)

		// 1. Enter the parent Pod's netns and create the veth pair with the
		//    peer placed directly into isoNS as "eth0".
		if err := unix.Setns(podNS, unix.CLONE_NEWNET); err != nil {
			errCh <- fmt.Errorf("setns pod netns %s: %w", podNSPath, err)
			return
		}
		if err := nlCreateVeth(podIfName, DefaultSandboxIfName, isoNS); err != nil {
			errCh <- fmt.Errorf("create veth %s <-> %s: %w", podIfName, DefaultSandboxIfName, err)
			return
		}
		podIdx, err := ifIndexByName(podIfName)
		if err != nil {
			errCh <- fmt.Errorf("lookup index for %s: %w", podIfName, err)
			return
		}
		if err := nlAddIPv4Addr(podIdx, podIP, DefaultProxyPrefixLen); err != nil {
			errCh <- fmt.Errorf("assign %s/%d to %s: %w", DefaultProxyPodIP, DefaultProxyPrefixLen, podIfName, err)
			return
		}
		if err := bringLinkUp(podIfName); err != nil {
			errCh <- fmt.Errorf("bring up %s: %w", podIfName, err)
			return
		}

		// 2. Enter the isolated Kata netns, assign 169.254.200.2/30 to eth0,
		//    and bring it UP (deliberately adding NO default route).
		if err := unix.Setns(isoNS, unix.CLONE_NEWNET); err != nil {
			errCh <- fmt.Errorf("setns isolated netns %s: %w", isolatedNSPath, err)
			return
		}
		isoIdx, err := ifIndexByName(DefaultSandboxIfName)
		if err != nil {
			errCh <- fmt.Errorf("lookup index for %s in isolated netns: %w", DefaultSandboxIfName, err)
			return
		}
		if err := nlAddIPv4Addr(isoIdx, sandboxIP, DefaultProxyPrefixLen); err != nil {
			errCh <- fmt.Errorf("assign %s/%d to %s: %w", DefaultProxySandboxIP, DefaultProxyPrefixLen, DefaultSandboxIfName, err)
			return
		}
		if err := bringLinkUp(DefaultSandboxIfName); err != nil {
			errCh <- fmt.Errorf("bring up %s in isolated netns: %w", DefaultSandboxIfName, err)
			return
		}

		errCh <- nil
	}()

	return <-errCh
}

// DetachProxyVeth removes the Pod-side veth interface from podNSPath if it
// still exists (ignoring ENOENT/ENODEV when the Pod netns is already gone).
func DetachProxyVeth(podNSPath, podIfName string) error {
	if podNSPath == "" || podIfName == "" {
		return nil
	}
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		origNS, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			errCh <- err
			return
		}
		defer func() {
			_ = unix.Setns(origNS, unix.CLONE_NEWNET)
			_ = unix.Close(origNS)
		}()

		podNS, err := unix.Open(podNSPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, unix.ENOENT) {
				errCh <- nil
				return
			}
			errCh <- err
			return
		}
		defer unix.Close(podNS)

		if err := unix.Setns(podNS, unix.CLONE_NEWNET); err != nil {
			errCh <- err
			return
		}
		idx, err := ifIndexByName(podIfName)
		if err != nil {
			errCh <- nil
			return
		}
		if err := nlDeleteLink(idx); err != nil && !errors.Is(err, unix.ENODEV) && !errors.Is(err, unix.ENOENT) {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	return <-errCh
}

func bringLinkUp(name string) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP | unix.IFF_RUNNING)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

func ifIndexByName(name string) (int32, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return 0, err
	}
	return int32(iface.Index), nil
}

// --- Minimal pure-Go NETLINK_ROUTE helpers (zero external dependencies) ---

func rtaAlign(n int) int { return (n + 3) &^ 3 }

func appendAttr(buf []byte, attrType uint16, payload []byte) []byte {
	attrLen := 4 + len(payload)
	padded := rtaAlign(attrLen)
	start := len(buf)
	buf = append(buf, make([]byte, padded)...)
	binary.LittleEndian.PutUint16(buf[start:start+2], uint16(attrLen))
	binary.LittleEndian.PutUint16(buf[start+2:start+4], attrType)
	copy(buf[start+4:], payload)
	return buf
}

func appendNestedAttr(buf []byte, attrType uint16, build func([]byte) []byte) []byte {
	start := len(buf)
	buf = append(buf, 0, 0, 0, 0)
	buf = build(buf)
	attrLen := len(buf) - start
	binary.LittleEndian.PutUint16(buf[start:start+2], uint16(attrLen))
	binary.LittleEndian.PutUint16(buf[start+2:start+4], attrType|unix.NLA_F_NESTED)
	if pad := rtaAlign(attrLen) - attrLen; pad > 0 {
		buf = append(buf, make([]byte, pad)...)
	}
	return buf
}

func appendU32Attr(buf []byte, attrType uint16, val uint32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], val)
	return appendAttr(buf, attrType, b[:])
}

func appendStringAttr(buf []byte, attrType uint16, s string) []byte {
	return appendAttr(buf, attrType, append([]byte(s), 0))
}

func buildCreateVethMsg(podIfName, peerIfName string, peerNetNSFD int) []byte {
	msg := make([]byte, unix.NLMSG_HDRLEN+unix.SizeofIfInfomsg)
	// NlMsghdr filled in nlSendRecv; IfInfomsg stays zero (AF_UNSPEC).
	msg = appendStringAttr(msg, unix.IFLA_IFNAME, podIfName)
	msg = appendNestedAttr(msg, unix.IFLA_LINKINFO, func(b []byte) []byte {
		b = appendStringAttr(b, unix.IFLA_INFO_KIND, "veth")
		b = appendNestedAttr(b, unix.IFLA_INFO_DATA, func(b []byte) []byte {
			return appendNestedAttr(b, vethInfoPeer, func(b []byte) []byte {
				b = append(b, make([]byte, unix.SizeofIfInfomsg)...)
				b = appendStringAttr(b, unix.IFLA_IFNAME, peerIfName)
				b = appendU32Attr(b, unix.IFLA_NET_NS_FD, uint32(peerNetNSFD))
				return b
			})
		})
		return b
	})
	return msg
}

func nlCreateVeth(podIfName, peerIfName string, peerNetNSFD int) error {
	msg := buildCreateVethMsg(podIfName, peerIfName, peerNetNSFD)
	return nlSendRecv(unix.RTM_NEWLINK, unix.NLM_F_REQUEST|unix.NLM_F_CREATE|unix.NLM_F_EXCL|unix.NLM_F_ACK, msg)
}

func nlDeleteLink(ifIndex int32) error {
	msg := make([]byte, unix.NLMSG_HDRLEN+unix.SizeofIfInfomsg)
	ifm := (*unix.IfInfomsg)(unsafe.Pointer(&msg[unix.NLMSG_HDRLEN]))
	ifm.Family = unix.AF_UNSPEC
	ifm.Index = ifIndex
	return nlSendRecv(unix.RTM_DELLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, msg)
}

func nlAddIPv4Addr(ifIndex int32, ip4 net.IP, prefixLen uint8) error {
	msg := make([]byte, unix.NLMSG_HDRLEN+unix.SizeofIfAddrmsg)
	ifa := (*unix.IfAddrmsg)(unsafe.Pointer(&msg[unix.NLMSG_HDRLEN]))
	ifa.Family = unix.AF_INET
	ifa.Prefixlen = prefixLen
	ifa.Index = uint32(ifIndex)
	msg = appendAttr(msg, unix.IFA_LOCAL, ip4)
	msg = appendAttr(msg, unix.IFA_ADDRESS, ip4)
	return nlSendRecv(unix.RTM_NEWADDR, unix.NLM_F_REQUEST|unix.NLM_F_CREATE|unix.NLM_F_REPLACE|unix.NLM_F_ACK, msg)
}

func nlSendRecv(msgType, flags uint16, msg []byte) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}

	hdr := (*unix.NlMsghdr)(unsafe.Pointer(&msg[0]))
	hdr.Len = uint32(len(msg))
	hdr.Type = msgType
	hdr.Flags = flags
	hdr.Seq = 1

	if err := unix.Sendto(fd, msg, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}

	resp := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, resp, 0)
	if err != nil {
		return err
	}
	if n < unix.NLMSG_HDRLEN {
		return fmt.Errorf("short netlink response (%d bytes)", n)
	}
	rhdr := (*unix.NlMsghdr)(unsafe.Pointer(&resp[0]))
	if rhdr.Type == unix.NLMSG_ERROR {
		if n < unix.NLMSG_HDRLEN+4 {
			return fmt.Errorf("truncated NLMSG_ERROR (%d bytes)", n)
		}
		errno := int32(binary.LittleEndian.Uint32(resp[unix.NLMSG_HDRLEN : unix.NLMSG_HDRLEN+4]))
		if errno == 0 {
			return nil
		}
		return syscall.Errno(-errno)
	}
	return nil
}
