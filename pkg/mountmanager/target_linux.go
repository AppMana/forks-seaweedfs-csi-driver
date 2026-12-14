//go:build linux

package mountmanager

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"k8s.io/mount-utils"
)

var kubeMounter = mount.New("")

var lazyUnmount = LazyUnmount

// statfsFn checks that the FUSE connection behind a path still answers.
var statfsFn = func(path string) error {
	var st syscall.Statfs_t
	return syscall.Statfs(path, &st)
}

func isLikelyNotMountPoint(path string) (bool, error) {
	return kubeMounter.IsLikelyNotMountPoint(path)
}

// ensureTargetClean makes sure targetPath is ready for a fresh weed
// mount: any existing or corrupted mount is unmounted, and the path is
// (re-)created as a plain directory for FUSE to mount over.
func ensureTargetClean(targetPath string) error {
	notMnt, err := kubeMounter.IsLikelyNotMountPoint(targetPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Path does not exist, which is a clean state. Directory will be created below.
		} else if mount.IsCorruptedMnt(err) {
			glog.Warningf("Target path %s is a corrupted mount, attempting to unmount", targetPath)
			if unmountErr := kubeMounter.Unmount(targetPath); unmountErr != nil {
				glog.Warningf("unmount corrupted mount %s failed: %v; trying lazy unmount", targetPath, unmountErr)
				if lazyErr := lazyUnmount(targetPath); lazyErr != nil {
					return fmt.Errorf("failed to unmount corrupted mount %s: regular unmount: %v; lazy unmount: %w", targetPath, unmountErr, lazyErr)
				}
			}
		} else {
			return err
		}
	} else if !notMnt {
		glog.Infof("Target path %s is an existing mount, attempting to unmount", targetPath)
		if unmountErr := kubeMounter.Unmount(targetPath); unmountErr != nil {
			return fmt.Errorf("failed to unmount existing mount %s: %w", targetPath, unmountErr)
		}
	}

	return os.MkdirAll(targetPath, 0755)
}

// liveMount reports whether target is a mount whose FUSE connection answers.
// A statfs that does not answer in time counts as live: the mount may be
// busy, and the node plugin's health checks deal with one that is dead.
func liveMount(target string, statfs func(string) error, wait time.Duration) bool {
	notMnt, err := kubeMounter.IsLikelyNotMountPoint(target)
	if err != nil || notMnt {
		return false
	}
	result := make(chan error, 1)
	go func() { result <- statfs(target) }()
	select {
	case err := <-result:
		return err == nil
	case <-time.After(wait):
		return true
	}
}

// unmountAfterExit unmounts the target of a weed mount that has exited. A
// weed mount that stops normally unmounts its target itself; umount of a path
// that is no longer a mount point only fails with EINVAL, so such a target is
// left alone. A target that is still mounted, or whose FUSE connection died
// with the process, is unmounted, lazily if a regular unmount fails.
func unmountAfterExit(target string) {
	notMnt, err := kubeMounter.IsLikelyNotMountPoint(target)
	if err == nil && notMnt {
		return
	}
	if err != nil && os.IsNotExist(err) {
		return
	}
	if err := kubeMounter.Unmount(target); err != nil {
		glog.Warningf("umount %s after weed mount exit failed: %v; trying lazy unmount", target, err)
		if lazyErr := lazyUnmount(target); lazyErr != nil {
			glog.Warningf("lazy unmount %s after weed mount exit failed: %v", target, lazyErr)
		}
	}
}

// waitForMount waits until path is a mount point. It gives up when the
// weed mount process exits first, as nothing would mount path then.
func waitForMount(path string, timeout time.Duration, process *weedMountProcess) error {
	var elapsed time.Duration
	interval := 10 * time.Millisecond

	for {
		notMount, err := kubeMounter.IsLikelyNotMountPoint(path)
		if err != nil {
			return err
		}
		if !notMount {
			return nil
		}

		select {
		case <-process.exited:
			return formatEarlyExitError(path, process)
		case <-time.After(interval):
		}
		elapsed += interval
		if elapsed >= timeout {
			return errors.New("timeout waiting for mount")
		}
	}
}
