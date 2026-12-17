//go:build linux

package netns

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestPodIfName(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"abcdef1234567890", "mxpabcdef12"},
		{"abc", "mxpabc"},
		{"", "mxp0"},
	}
	for _, tc := range tests {
		got := PodIfName(tc.in)
		if got != tc.want {
			t.Errorf("PodIfName(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if len(got) >= unix.IFNAMSIZ {
			t.Errorf("PodIfName(%q) length %d >= IFNAMSIZ (%d)", tc.in, len(got), unix.IFNAMSIZ)
		}
	}
}

func TestBuildCreateVethMsgAligned(t *testing.T) {
	msg := buildCreateVethMsg("mxp12345678", DefaultSandboxIfName, 42)
	if len(msg)%4 != 0 {
		t.Fatalf("netlink message length %d is not 4-byte aligned", len(msg))
	}
	minLen := unix.NLMSG_HDRLEN + unix.SizeofIfInfomsg
	if len(msg) <= minLen {
		t.Fatalf("netlink message too short: %d <= %d", len(msg), minLen)
	}
}
