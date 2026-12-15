//go:build linux

package netns

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

const defaultNetNSDir = "/var/run/netns"

// CreateIsolatedLoopback creates a brand-new Linux network namespace bind-mounted
// at /var/run/netns/<name> with NO CNI plumbing (only loopback "lo" brought UP).
// This enforces Milestone 1 / KEP-6313 network isolation: 0 Pod IPs, no eth0,
// and no path to the parent Pod's 127.0.0.1 listeners.
func CreateIsolatedLoopback(name string) (string, error) {
	if err := os.MkdirAll(defaultNetNSDir, 0755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", defaultNetNSDir, err)
	}
	nsPath := filepath.Join(defaultNetNSDir, name)
	// Ensure no stale file exists at nsPath.
	_ = unix.Unmount(nsPath, unix.MNT_DETACH)
	_ = os.Remove(nsPath)

	f, err := os.OpenFile(nsPath, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0444)
	if err != nil {
		return "", fmt.Errorf("create netns mount point %s: %w", nsPath, err)
	}
	_ = f.Close()

	errCh := make(chan error, 1)
	go func() {
		// Lock OS thread so CLONE_NEWNET only affects this dedicated goroutine thread
		// and never leaks into the rest of the shim process.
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

		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			errCh <- fmt.Errorf("unshare(CLONE_NEWNET): %w", err)
			return
		}

		// Bring up loopback (lo) inside the new netns using SIOCSIFFLAGS.
		if err := bringLoopbackUp(); err != nil {
			errCh <- fmt.Errorf("bring up loopback: %w", err)
			return
		}

		// Bind-mount /proc/thread-self/ns/net onto nsPath so Kata can enter it.
		if err := unix.Mount("/proc/thread-self/ns/net", nsPath, "none", unix.MS_BIND, ""); err != nil {
			errCh <- fmt.Errorf("bind-mount netns to %s: %w", nsPath, err)
			return
		}
		errCh <- nil
	}()

	if err := <-errCh; err != nil {
		_ = os.Remove(nsPath)
		return "", err
	}
	return nsPath, nil
}

// Remove unmounts and deletes the isolated network namespace mount point.
func Remove(nsPath string) error {
	if nsPath == "" {
		return nil
	}
	if err := unix.Unmount(nsPath, unix.MNT_DETACH); err != nil && err != syscall.EINVAL && err != syscall.ENOENT {
		return fmt.Errorf("unmount netns %s: %w", nsPath, err)
	}
	if err := os.Remove(nsPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove netns %s: %w", nsPath, err)
	}
	return nil
}

func bringLoopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP | unix.IFF_RUNNING)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}
