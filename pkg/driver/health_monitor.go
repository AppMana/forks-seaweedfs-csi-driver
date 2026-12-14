package driver

import (
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
)

const (
	defaultHealthCheckInterval = 30 * time.Second
	// defaultHealthCheckTimeout bounds any single isHealthyFn call so a
	// frozen FUSE daemon (os.ReadDir blocked in the kernel) cannot stall
	// the health monitor goroutine indefinitely.
	// 30s: first-touch UNC access and ReadDir under concurrent IO load
	// on Windows can legitimately exceed several seconds; a tight bound
	// here false-positives and tears down healthy mounts.
	defaultHealthCheckTimeout = 30 * time.Second

	// defaultUnhealthyThreshold is the number of consecutive failed
	// checks before recovery runs. A dead mount fails instantly, so
	// real failures still recover within ~3 sweep intervals.
	defaultUnhealthyThreshold = 3

	// defaultHungMountAfter is how long a staging mount may leave every
	// probe unanswered before it counts as dead. weed mount answers every
	// FUSE request within 60 s, so a mount still silent after that across
	// defaultUnhealthyThreshold timed-out probes is hung, not busy.
	defaultHungMountAfter = 60 * time.Second
)

func (ns *NodeServer) startHealthMonitor(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		glog.Infof("health monitor started with interval %v", interval)
		for {
			select {
			case <-ticker.C:
				ns.runHealthCheckTick()
			case <-ns.stopCh:
				glog.Infof("health monitor stopped")
				return
			}
		}
	}()
}

// runHealthCheckTick runs one health check pass with panic recovery so
// that an unexpected crash inside checkAndRecoverVolumes or recoverVolume
// does not silently disable self-healing for the lifetime of the pod.
func (ns *NodeServer) runHealthCheckTick() {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("health monitor: recovered from panic: %v\n%s", r, debug.Stack())
		}
	}()
	ns.checkAndRecoverVolumes()
}

// healthResult is the tri-state outcome of a mount health probe. The
// distinction between "dead" and "slow" is load-bearing: only a mount
// that is *definitively* dead may be torn down and re-staged. A probe
// that merely timed out means the FUSE daemon is busy under IO load
// (large sequential GPU reads/writes stall os.ReadDir behind queued
// filer I/O) — tearing that mount down would rip a live, working mount
// out from under a running pod and hand it ENOTCONN.
type healthResult int

const (
	// healthOK: the probe returned and reported the mount responsive.
	healthOK healthResult = iota
	// healthDead: the probe returned *quickly* reporting the mount is
	// not usable. A dead FUSE fails syscalls with ENOTCONN immediately
	// (mount.IsCorruptedMnt), so a fast negative is a definitive death
	// signal and the only state that authorizes destructive recovery.
	healthDead
	// healthSlow: the probe did not return within the timeout. This is
	// "busy", not "dead" — it must never trigger a teardown. Retried on
	// the next tick.
	healthSlow
)

func (r healthResult) String() string {
	switch r {
	case healthOK:
		return "ok"
	case healthDead:
		return "dead"
	case healthSlow:
		return "slow"
	default:
		return "unknown"
	}
}

func (ns *NodeServer) checkTimeout() time.Duration {
	if ns.healthCheckTimeout > 0 {
		return ns.healthCheckTimeout
	}
	return defaultHealthCheckTimeout
}

// checkHealth runs isHealthyFn with a timeout so a hung FUSE daemon
// cannot stall the monitor sweep. It reports a tri-state:
//
//   - a fast "healthy" return  -> healthOK
//   - a fast "unhealthy" return -> healthDead (definitive: a real dead
//     FUSE returns ENOTCONN immediately, it does not block)
//   - a timeout                 -> healthSlow (busy under load; NOT dead)
//
// Only healthDead authorizes recovery. Collapsing a timeout into "dead"
// (as the pre-fix code did) is exactly what let a slow-but-alive mount
// be torn down under IO load. The background goroutine is allowed to
// leak on timeout — it will exit whenever the underlying filesystem
// call eventually returns.
//
// The inner goroutine has its own panic recovery so a crashing
// isHealthyFn cannot take down the whole driver process. A panic is
// reported as healthDead (fast, definitive) so the caller does not wait
// for the timeout.
func (ns *NodeServer) checkHealth(path string) healthResult {
	result, _ := ns.checkHealthUnanswered(path)
	return result
}

// healthProbe is one in-flight health probe of a path. Checks that arrive
// while it is still blocked attach to it, so a mount that never answers
// is seen as one probe left unanswered ever longer, not as a series of
// fresh probes that each merely timed out.
type healthProbe struct {
	start  time.Time
	done   chan struct{}
	result healthResult
}

var healthProbes sync.Map // map[string]*healthProbe

// checkHealthUnanswered is checkHealth that also reports, for healthSlow,
// how long the mount has left the probe in flight for path unanswered:
// the health probe itself or the statfs probe inside it, whichever
// started first.
func (ns *NodeServer) checkHealthUnanswered(path string) (healthResult, time.Duration) {
	p, loaded := healthProbes.LoadOrStore(path, &healthProbe{start: time.Now(), done: make(chan struct{})})
	probe := p.(*healthProbe)
	if !loaded {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					glog.Errorf("health monitor: health check for %s panicked: %v\n%s", path, r, debug.Stack())
					probe.result = healthDead
				}
				close(probe.done)
				// CompareAndDelete so a probe orphaned by
				// resetStatfsProbe cannot remove a newer probe's entry.
				healthProbes.CompareAndDelete(path, probe)
			}()
			probe.result = ns.probeHealth(path)
		}()
	}
	timeout := ns.checkTimeout()
	select {
	case <-probe.done:
		if probe.result != healthSlow {
			return probe.result, 0
		}
		unanswered := statfsProbeUnanswered(path)
		glog.Warningf("health monitor: health check for %s did not get an answer from the mount (unanswered for %v); treating as slow (busy), NOT dead — will retry", path, unanswered.Round(time.Second))
		return healthSlow, unanswered
	case <-time.After(timeout):
		unanswered := max(time.Since(probe.start), statfsProbeUnanswered(path))
		glog.Warningf("health monitor: health check for %s timed out after %v (unanswered for %v); treating as slow (busy), NOT dead — will retry", path, timeout, unanswered.Round(time.Second))
		return healthSlow, unanswered
	}
}

// probeHealth runs one health probe. healthProbeFn reports the tri-state
// directly, so a statfs probe that timed out inside it is healthSlow no
// matter which of the two equal timeouts fires first. Without it,
// isHealthyFn's fast false is healthDead.
func (ns *NodeServer) probeHealth(path string) healthResult {
	if ns.healthProbeFn != nil {
		return ns.healthProbeFn(path)
	}
	if ns.isHealthyFn(path) {
		return healthOK
	}
	return healthDead
}

// checkAndRecoverVolumes iterates the volume map and launches one
// background goroutine per volume to perform its health check and any
// needed recovery work. The sweep loop itself only touches the
// in-flight set — it does not block on health checks, so a single hung
// FUSE can never stall inspection of other volumes.
//
// ns.activeRecoveries deduplicates in-flight work: if a recovery for a
// given volumeID is already running (e.g. because the previous sweep's
// goroutine is blocked on a slow unmount), the new sweep skips it
// instead of spawning a second goroutine that would just pile up on
// the same mutex. This prevents goroutine exhaustion when a volume is
// stuck.
func (ns *NodeServer) checkAndRecoverVolumes() {
	ns.volumes.Range(func(key, value interface{}) bool {
		volumeID := key.(string)
		vol := value.(*Volume)

		if vol.StagedPath == "" {
			return true
		}
		ns.launchVolumeHealthCheck(volumeID)
		return true
	})
}

// launchVolumeHealthCheck spawns the per-volume health check goroutine
// if one is not already running for this volumeID. The goroutine is the
// place where slow work (checkHealth, unmount, re-mount, re-bind) runs.
// Tests synchronize via ns.recoveryWg.
func (ns *NodeServer) launchVolumeHealthCheck(volumeID string) {
	if _, loaded := ns.activeRecoveries.LoadOrStore(volumeID, struct{}{}); loaded {
		glog.V(4).Infof("health monitor: health check already in progress for volume %s, skipping", volumeID)
		return
	}

	ns.recoveryWg.Add(1)
	go func() {
		defer ns.recoveryWg.Done()
		defer ns.activeRecoveries.Delete(volumeID)
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("health monitor: health check for volume %s panicked: %v\n%s", volumeID, r, debug.Stack())
			}
		}()
		ns.performVolumeHealthCheck(volumeID)
	}()
}

// performVolumeHealthCheck runs inside the per-volume goroutine. It
// does the potentially-slow health checks off the sweep thread and
// dispatches to full recovery or publish-retry as needed.
func (ns *NodeServer) performVolumeHealthCheck(volumeID string) {
	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)
	if vol.StagedPath == "" {
		return
	}

	result, unanswered := ns.checkHealthUnanswered(vol.StagedPath)
	switch result {
	case healthSlow:
		// A slow probe alone is not evidence of death: reset the
		// consecutive-death counter and leave the mount alone. Tearing
		// down a mount that is merely busy is the bug that handed running
		// pods "Transport endpoint is not connected". Only a mount that
		// leaves one probe unanswered past the request bound of weed
		// mount is hung.
		vol.healthFailCount.Store(0)
		streak := vol.noteUnhealthy()
		if streak < defaultUnhealthyThreshold || unanswered <= ns.hungAfter() {
			glog.Warningf("health monitor: staging mount for volume %s at %s is slow (health check timed out, %d consecutive, probe unanswered for %v); not recovering", volumeID, vol.StagedPath, streak, unanswered.Round(time.Second))
			return
		}
		msg := fmt.Sprintf("staging mount %s has left a health probe unanswered for %v across %d consecutive health checks, longer than weed mount takes to answer any request; treating it as dead", vol.StagedPath, unanswered.Round(time.Second), streak)
		vol.setAbnormal(msg)
		glog.Errorf("health monitor: volume %s: %s", volumeID, msg)
		ns.recoverHungVolume(volumeID)
		return
	case healthDead:
		vol.noteUnhealthy()
		n := vol.healthFailCount.Add(1)
		if n < defaultUnhealthyThreshold {
			glog.Warningf("health monitor: staging mount for volume %s failed check %d/%d at %s", volumeID, n, defaultUnhealthyThreshold, vol.StagedPath)
			return
		}
		vol.healthFailCount.Store(0)
		msg := fmt.Sprintf("staging mount %s failed %d consecutive health checks: the FUSE mount is dead", vol.StagedPath, defaultUnhealthyThreshold)
		vol.setAbnormal(msg)
		glog.Warningf("health monitor: detected unhealthy staging mount for volume %s at %s (%d consecutive failures)", volumeID, vol.StagedPath, defaultUnhealthyThreshold)
		ns.recoverVolume(volumeID)
		if vol.hasPodMounts() {
			ns.retryPublishPaths(volumeID)
		}
		return
	}
	vol.healthFailCount.Store(0)
	vol.noteHealthy()

	// Staging is alive; check whether any publish bind mounts have
	// been dropped (e.g. from a previous partial recovery) and need
	// to be re-bound without tearing down the FUSE mount.
	if ns.hasUnhealthyPublishPath(vol) {
		glog.Warningf("health monitor: detected unhealthy publish mount for volume %s", volumeID)
		ns.retryPublishPaths(volumeID)
	} else if vol.mountStateStale.Load() {
		// Nothing is left to repair, but the last save of the mount state
		// failed.
		ns.saveStaleMountState(volumeID)
	}
	ns.repairContainerMounts(volumeID)
}

// saveStaleMountState saves the mount state of a volume whose last save
// failed, so that a restart does not restore what the volume no longer
// tracks, such as the dead device of a repair that has finished since.
func (ns *NodeServer) saveStaleMountState(volumeID string) {
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)
	if !vol.mountStateStale.Load() {
		return
	}
	if err := ns.saveMountState(vol); err != nil {
		glog.Warningf("mount state: could not record volume %s: %v", volumeID, err)
	}
}

// repairContainerMounts puts every running container the volume is
// published to back on the live staging mount if it holds an older mount
// of the volume whose FUSE daemon is gone. The host-side publish bind can
// be healthy while the container's is not: the container runtime binds the
// volume into the container with private propagation, so neither a
// recovery nor kubelet unstaging and re-staging the volume under a running
// pod reaches the container's mount. Running this on every sweep, rather
// than only right after a recovery, repairs a container whichever event
// left it on a dead mount, including one that happened while this plugin
// was not running.
func (ns *NodeServer) repairContainerMounts(volumeID string) {
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)
	if vol.StagedPath == "" {
		return
	}
	vol.publishPaths.Range(func(k, _ interface{}) bool {
		repairStaleContainerMounts(k.(string), vol.StagedPath)
		return true
	})
}

// isDeadMount reports whether path is a mount whose daemon is dead. The
// probe is bounded like checkHealth and deduplicated per path: a timeout
// is inconclusive — a live but hung mount — which must not be detached
// and removed underneath containers unless the probe has been left
// unanswered longer than hungAfter, which zero disables.
func isDeadMount(path string, hungAfter time.Duration) bool {
	err, probed := probeStatfs(path)
	if !probed {
		if unanswered := statfsProbeUnanswered(path); hungAfter > 0 && unanswered > hungAfter {
			glog.Warningf("health monitor: statfs probe for %s unanswered for %v; the mount is hung", path, unanswered.Round(time.Second))
			return true
		}
		glog.Warningf("health monitor: statfs probe for %s timed out, treating the mount as live", path)
		return false
	}
	return isCorruptedMount(err)
}

func (ns *NodeServer) hungAfter() time.Duration {
	if ns.hungMountAfter > 0 {
		return ns.hungMountAfter
	}
	return defaultHungMountAfter
}

// hasUnhealthyPublishPath returns true if any of the Volume's tracked
// publish paths is not currently a live, readable mount point. It uses
// the same isHealthyFn as staging so behavior stays consistent across
// both mount levels. This runs inside the per-volume goroutine so a
// slow check for one volume does not affect others.
func (ns *NodeServer) hasUnhealthyPublishPath(vol *Volume) bool {
	unhealthy := false
	vol.publishPaths.Range(func(k, _ interface{}) bool {
		// Only a definitively dead publish bind mount needs re-binding.
		// A slow probe (healthSlow) is the mount being busy, not gone —
		// re-binding it would unmount a live path under a running pod.
		if ns.checkHealth(k.(string)) == healthDead {
			unhealthy = true
			return false
		}
		return true
	})
	return unhealthy
}

// tearDownStalePublishBind unmounts a publish bind, falling back to
// mount.CleanupMountPoint if the regular unmount fails. Returns true
// only if the path is no longer a mount point — callers must skip
// re-publishing when false, since Volume.Publish short-circuits on
// any pre-existing mount and would falsely claim success against the
// dead FUSE.
func (ns *NodeServer) tearDownStalePublishBind(path, volumeID string) bool {
	if err := ns.unmountFn(path); err == nil {
		resetStatfsProbe(path)
		return true
	} else {
		glog.Warningf("health monitor: unmount publish path %s for volume %s failed: %v, trying force cleanup", path, volumeID, err)
	}
	if cleanupErr := cleanupMountPoint(path); cleanupErr != nil {
		glog.Errorf("health monitor: force cleanup of publish path %s for volume %s also failed: %v; skipping re-publish to avoid Publish() falsely satisfying the stale mount", path, volumeID, cleanupErr)
		return false
	}
	resetStatfsProbe(path)
	return true
}

// retryPublishPaths re-binds publish paths whose bind mount has gone
// missing while the underlying staging FUSE mount is still alive. This
// is the second-chance path for publish failures that happened during a
// previous recoverVolume sweep. A pod's own mount whose daemon has died
// is published again as well.
func (ns *NodeServer) retryPublishPaths(volumeID string) {
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		return
	}
	vol := val.(*Volume)

	// If staging has definitively died since the sweep, let the next
	// tick's full-recovery path handle the binds instead of fighting the
	// race here. A slow (busy) staging mount is left alone. A pod's own
	// mount does not depend on staging.
	stagingResult := ns.checkHealth(vol.StagedPath)
	stagingHealthy := stagingResult == healthOK
	if stagingResult == healthDead && !vol.hasPodMounts() {
		glog.Infof("health monitor: staging for volume %s became unhealthy before publish retry; deferring to full recovery", volumeID)
		return
	}

	republished := false
	vol.publishPaths.Range(func(k, v interface{}) bool {
		path := k.(string)
		readOnly := v.(bool)
		pm, own := vol.podMounts.Load(path)
		// Only re-bind a definitively dead publish path. Leave healthy
		// and merely-slow (busy) paths untouched.
		if (!stagingHealthy && !own) || ns.checkHealth(path) != healthDead {
			return true
		}
		glog.Warningf("health monitor: re-binding publish path %s for volume %s", path, volumeID)
		if own {
			// Only this pod uses the mount, and a failed probe is no
			// proof that its daemon is gone.
			if notMnt, err := isLikelyNotMountPointFn(path); err == nil && !notMnt && !isDeadMount(path, 0) {
				glog.Errorf("health monitor: refusing to stop the mount of volume %s at %s — its daemon still answers", volumeID, path)
				return true
			} else if err != nil && !os.IsNotExist(err) && !isCorruptedMount(err) {
				glog.Errorf("health monitor: refusing to stop the mount of volume %s at %s — the probe proves no dead daemon: %v", volumeID, path, err)
				return true
			}
		}
		// The pod's containers keep the mount they were given, and only its
		// device tells it apart there from the mounts of other volumes,
		// which may be dead as well. It is recorded before the path is
		// cleaned up and kept until the containers get the new mount.
		oldDevice := ns.containerDevice(vol, path, pm)
		if recordedDevice, ok := vol.deadMountDevices.Load(path); oldDevice != "" && (!ok || recordedDevice != oldDevice) {
			vol.deadMountDevices.Store(path, oldDevice)
			vol.mountStateStale.Store(true)
		}
		if own {
			if err := ns.unmountForPod(volumeID, path, pm.(*podMount)); err != nil {
				glog.Errorf("health monitor: failed to stop the dead mount at publish path %s: %v", path, err)
				return true
			}
			if stagingHealthy {
				vol.podMounts.Delete(path)
			}
			republished = true
		} else if !ns.tearDownStalePublishBind(path, volumeID) {
			// Volume.Publish short-circuits on any pre-existing mount; if we
			// cannot tear the stale bind down, calling it would falsely
			// claim success against the dead FUSE. Defer to the next sweep.
			return true
		}
		source := path
		var err error
		if stagingHealthy {
			source, err = ns.publish(vol, vol.StagedPath, path, readOnly)
		} else {
			err = ns.mountForPod(vol, path, readOnly)
		}
		if err != nil {
			glog.Errorf("health monitor: failed to re-bind publish path %s for volume %s: %v", path, volumeID, err)
			return true
		}
		glog.Infof("health monitor: successfully re-bound publish path %s for volume %s", path, volumeID)
		republished = true

		replaceDeadContainerMounts(path, source, oldDevice, readOnly)
		vol.deadMountDevices.Delete(path)
		if stagingHealthy {
			repairStaleContainerMounts(path, vol.StagedPath)
		}
		return true
	})
	// A path can have changed between a bind and a mount of its own.
	if republished || vol.mountStateStale.Load() {
		if err := ns.saveMountState(vol); err != nil {
			glog.Warningf("mount state: could not record the publish paths of volume %s: %v", volumeID, err)
		}
	}
}

// remountInContainersFn replaces the dead mount of a device in the
// containers of a pod and returns how many it could not replace.
// Overridable in tests.
var remountInContainersFn = remountInContainers

// containerDevice returns the device of the mount that the containers of
// the pod at path were given: the dead mount recorded for a repair of the
// path that has not finished, else the mount at path if there still is
// one, else the pod's own mount as it was made. It returns "" if none of
// them is known.
func (ns *NodeServer) containerDevice(vol *Volume, path string, pm any) string {
	if device, ok := vol.deadMountDevices.Load(path); ok {
		return device.(string)
	}
	if device := ns.fuseMountDevice(path); device != "" {
		return device
	}
	if pm != nil {
		return pm.(*podMount).device
	}
	return ""
}

// replaceDeadContainerMounts gives the containers of the pod at path, which
// may still show the dead mount of oldDevice, the mount at source instead.
func replaceDeadContainerMounts(path, source, oldDevice string, readOnly bool) {
	if oldDevice == "" {
		glog.Warningf("health monitor: the device of the mount that the containers at %s were given is not known; if it is dead, they keep it until their pod restarts", path)
		return
	}
	if unreplaced := remountInContainersFn(path, source, oldDevice, readOnly); unreplaced > 0 {
		glog.Warningf("health monitor: %d container mount(s) of the pod at %s could not be replaced; the pod must be restarted", unreplaced, path)
	}
}

func (ns *NodeServer) recoverVolume(volumeID string) {
	ns.recoverVolumeAs(volumeID, false)
}

// recoverHungVolume recovers a staging mount that stayed unanswered past
// the request bound of weed mount. Its rechecks accept a timed-out probe
// as confirmation; a probe that answers healthy still aborts.
func (ns *NodeServer) recoverHungVolume(volumeID string) {
	ns.recoverVolumeAs(volumeID, true)
}

func (ns *NodeServer) recoverVolumeAs(volumeID string, hung bool) {
	var hungAfter time.Duration
	if hung {
		hungAfter = ns.hungAfter()
	}
	// recheck probes path again: a dead mount stays confirmed, and a hung
	// one while its probe stays unanswered past hungAfter.
	recheck := func(path string) (healthResult, bool) {
		r, unanswered := ns.checkHealthUnanswered(path)
		return r, r == healthDead || (hungAfter > 0 && r == healthSlow && unanswered > hungAfter)
	}
	volumeMutex := ns.getVolumeMutex(volumeID)
	volumeMutex.Lock()
	defer volumeMutex.Unlock()

	// Re-load from map after acquiring lock (another goroutine may have replaced it)
	val, ok := ns.volumes.Load(volumeID)
	if !ok {
		glog.Infof("health monitor: volume %s no longer exists, skipping recovery", volumeID)
		return
	}
	vol := val.(*Volume)

	// Re-check health after acquiring lock. Recovery tears down the
	// staging FUSE and every publish bind mount, so it must only run
	// when the mount is *confirmed dead*. If the re-check comes back
	// healthy (recovered on its own) or slow (busy under load, not
	// dead), abort — tearing down a live mount here is precisely what
	// gives a running pod "Transport endpoint is not connected". A mount
	// already established as hung stays confirmed while it stays slow.
	if r, confirmed := recheck(vol.StagedPath); !confirmed {
		glog.Infof("health monitor: volume %s no longer confirmed dead (state=%s), skipping recovery", volumeID, r)
		return
	}

	if vol.volContext == nil {
		glog.Warningf("health monitor: cannot recover volume %s - no volume context available (volume was rebuilt from existing mount after CSI driver restart)", volumeID)
		return
	}

	ns.replaceDeadStagingWithRecheck(volumeID, vol, hung, hungAfter, recheck)
}

func (ns *NodeServer) replaceDeadStaging(volumeID string, vol *Volume) bool {
	recheck := func(path string) (healthResult, bool) {
		r := ns.checkHealth(path)
		return r, r == healthDead
	}
	return ns.replaceDeadStagingWithRecheck(volumeID, vol, false, 0, recheck)
}

// replaceDeadStagingWithRecheck replaces the unhealthy staging mount of vol with a fresh
// one and binds the volume's publish paths to it again. The caller holds the
// volume's mutex, has found the staging mount unhealthy, and vol has its
// volume context. It reports whether the volume has a fresh staging mount
// now, even if some publish paths are left for retryPublishPaths; when it
// does not, vol is left as it was for a later attempt.
func (ns *NodeServer) replaceDeadStagingWithRecheck(volumeID string, vol *Volume, hung bool, hungAfter time.Duration, recheck func(string) (healthResult, bool)) bool {
	stagingPath := vol.StagedPath

	// Collect publish paths before recovery
	type publishInfo struct {
		path     string
		readOnly bool
	}
	var publishes []publishInfo
	vol.publishPaths.Range(func(k, v interface{}) bool {
		// A pod's own mount does not depend on the staging mount.
		if _, own := vol.podMounts.Load(k); !own {
			publishes = append(publishes, publishInfo{k.(string), v.(bool)})
		}
		return true
	})

	// Capture the old FUSE mount's device identifier before cleanup.
	// After recovery the staging path will have a new device, so this
	// is the only chance to learn which device the containers' stale
	// bind mounts still reference. If staging is already unmounted,
	// derive the device from any publish bind — they target the same
	// FUSE, except one that an earlier recovery could not bind again.
	// Device-keyed remount avoids replacing a different volume's mount
	// when a pod has multiple CSI volumes.
	mounts, err := ns.listFuseMounts()
	if err != nil {
		glog.Warningf("health monitor: cannot list the mounts to find the device of the dead mount of volume %s: %v", volumeID, err)
	}
	oldDevice := mounts[stagingPath]
	for _, p := range publishes {
		if oldDevice != "" {
			break
		}
		if _, pending := vol.deadMountDevices.Load(p.path); !pending {
			oldDevice = mounts[p.path]
		}
	}
	// The containers of a path that an earlier recovery could not bind
	// again still show the mount that was dead then.
	containerDevice := func(path string) string {
		if device, ok := vol.deadMountDevices.Load(path); ok {
			return device.(string)
		}
		return oldDevice
	}

	glog.Infof("health monitor: recovering volume %s (%d publish paths)", volumeID, len(publishes))

	// Re-stage before touching publish binds: if re-stage fails, the
	// (broken) binds stay in place rather than leaving kubelet seeing
	// empty publish paths.

	// Step 1: Manager-level unmount. cleanupStagingFn only does a host
	// unmount + RemoveAll, leaving the manager thinking the volume is
	// still mounted, so the follow-up Mount would no-op onto a dead path.
	if vol.adopted {
		if notMnt, err := isLikelyNotMountPointFn(stagingPath); err == nil && !notMnt && !isDeadMount(stagingPath, hungAfter) {
			glog.Errorf("health monitor: refusing to stop the adopted mount of volume %s at %s — its daemon still answers; aborting recovery", volumeID, stagingPath)
			return false
		}
	}
	// A hung mount's weed process is still alive, so a volume rebuilt
	// without an unmounter asks the mount service to stop it by volume ID.
	unmounter := vol.unmounter
	if unmounter == nil && hung {
		if ns.volumeUnmounterFn == nil {
			glog.Errorf("health monitor: no mount service client to stop the hung mount of volume %s, aborting recovery", volumeID)
			return false
		}
		u, err := ns.volumeUnmounterFn(volumeID)
		if err != nil {
			glog.Errorf("health monitor: cannot reach the mount service to stop the hung mount of volume %s, aborting recovery: %v", volumeID, err)
			return false
		}
		unmounter = u
	}
	if unmounter != nil {
		if err := unmounter.Unmount(); err != nil {
			// Aborting is safer than continuing: RemoveAll on a path the
			// manager still considers mounted risks deleting user data
			// through a live FUSE.
			glog.Errorf("health monitor: unmount via mount manager failed for volume %s, aborting recovery: %v", volumeID, err)
			return false
		}
		// The mount was detached; an in-flight probe's result describes
		// the old mount and must not be reused for its replacement.
		resetStatfsProbe(stagingPath)
	}

	// A restarted manager can report successful idempotent Unmount while
	// having no record of the predecessor's dead kernel mount. This also
	// happens with a non-nil unmounter retained by the still-running CSI
	// plugin. Re-check after the RPC, then detach the confirmed-dead artifact
	// in either case. Never detach a mount that became healthy or merely slow.
	if r, confirmed := recheck(stagingPath); !confirmed {
		glog.Infof("health monitor: staging mount for volume %s no longer confirmed dead after manager unmount (state=%s), aborting recovery", volumeID, r)
		return false
	}

	// A dead FUSE still looks mounted: the kernel keeps the entry and
	// serves statx from cached inode attributes, so only a probe that
	// reaches the daemon tells a dead mount from a live one. Detach a
	// mounted path only when statfs proves it dead; a mount that answers
	// statfs, or whose probe timed out, may still serve I/O.
	if notMnt, err := isLikelyNotMountPointFn(stagingPath); err == nil && !notMnt {
		if !isDeadMount(stagingPath, hungAfter) {
			glog.Errorf("health monitor: refusing to clean up staging path %s for volume %s — still a mount point; aborting recovery to avoid data deletion", stagingPath, volumeID)
			return false
		}
		glog.Warningf("health monitor: staging mount for volume %s at %s is dead; detaching it before cleanup", volumeID, stagingPath)
		if ns.detachStagingFn == nil {
			if err := lazyUnmount(stagingPath); err != nil {
				glog.Errorf("health monitor: detaching dead staging mount %s for volume %s failed: %v; aborting recovery", stagingPath, volumeID, err)
				return false
			}
			resetStatfsProbe(stagingPath)
		}
	}
	if ns.detachStagingFn != nil {
		if err := ns.detachStagingFn(stagingPath); err != nil {
			glog.Errorf("health monitor: detach dead staging mount failed for volume %s, aborting recovery: %v", volumeID, err)
			return false
		}
		resetStatfsProbe(stagingPath)

		// Refuse to enter cleanupStagingFn while the path is still a mount
		// point — deleting through a live FUSE would delete remote data via
		// gRPC. The FUSE can still be alive here when vol.unmounter was nil
		// (rebuilt volume) or when wait()'s kubeMounter.Unmount silently failed.
		if mounted, err := isPathMounted(stagingPath); err == nil && mounted {
			glog.Errorf("health monitor: refusing to clean up staging path %s for volume %s — still a mount point; aborting recovery to avoid data deletion", stagingPath, volumeID)
			return false
		}
	}

	// Step 2: Clean up stale staging path
	if err := ns.cleanupStagingFn(stagingPath); err != nil {
		glog.Errorf("health monitor: failed to cleanup stale staging for volume %s: %v", volumeID, err)
		return false
	}

	// Step 3: Re-stage with a fresh FUSE mount.
	newVol, err := ns.stageNewVolume(volumeID, stagingPath, vol.volContext, vol.readOnly)
	if err != nil {
		glog.Errorf("health monitor: failed to re-stage volume %s: %v", volumeID, err)
		return false
	}

	// Step 4: Tear down stale publish binds. Volume.Publish short-circuits
	// on any pre-existing mount, so track which were actually unmounted —
	// re-publishing onto a stale bind would falsely claim success against
	// the dead FUSE.
	unmounted := make(map[string]bool, len(publishes))
	for _, p := range publishes {
		glog.Infof("health monitor: unmounting stale publish path %s for volume %s", p.path, volumeID)
		unmounted[p.path] = ns.tearDownStalePublishBind(p.path, volumeID)
	}

	// Step 5: Re-bind publish paths. Track failures and successes
	// separately so container-side mounts still get fixed for paths
	// that did recover.
	var failed, recovered []publishInfo
	for _, p := range publishes {
		newVol.AddPublishPath(p.path, p.readOnly)
		if !unmounted[p.path] {
			failed = append(failed, p)
			continue
		}
		glog.Infof("health monitor: re-publishing %s for volume %s", p.path, volumeID)
		if err := newVol.Publish(stagingPath, p.path, p.readOnly); err != nil {
			glog.Errorf("health monitor: failed to re-publish %s for volume %s: %v", p.path, volumeID, err)
			failed = append(failed, p)
		} else {
			recovered = append(recovered, p)
		}
	}

	// Step 6: Replace the volume in the map
	newVol.takePodMounts(vol)
	// retryPublishPaths binds the failed paths later, and then needs the
	// device that their containers still show.
	for _, p := range failed {
		if device := containerDevice(p.path); device != "" {
			newVol.deadMountDevices.Store(p.path, device)
		}
	}
	ns.volumes.Store(volumeID, newVol)
	// The new mount belongs to the current mount service. Record that, so
	// a restart does not look for it at the service of the old mount.
	if err := ns.saveMountState(newVol); err != nil {
		glog.Warningf("mount state: could not record the recovered mount of volume %s: %v", volumeID, err)
	}

	// Step 7: Replace stale FUSE mounts inside pod containers (rprivate
	// propagation blocks host-side changes from reaching them).
	// Device-keyed so we never touch another volume's mount in the
	// same pod, followed by the level-triggered pass for any older dead
	// mount of the same filer path.
	unknownDevice := false
	unreplaced := 0
	for _, p := range recovered {
		device := containerDevice(p.path)
		if device == "" {
			unknownDevice = true
		} else {
			unreplaced += remountInContainersFn(p.path, stagingPath, device, p.readOnly)
		}
		repairStaleContainerMounts(p.path, stagingPath)
	}
	if unknownDevice {
		glog.Errorf("health monitor: container-side remount for volume %s could not run — no device captured for the old FUSE mount; affected pods will need to be restarted manually because hasUnhealthyPublishPath only sees the (now healthy) host bind", volumeID)
	}
	// Nothing retries these either: the host binds are healthy again.
	if unreplaced > 0 {
		glog.Warningf("health monitor: volume %s recovered on the node, but %d container mount(s) could not be replaced; their pods must be restarted", volumeID, unreplaced)
	}

	if len(failed) > 0 {
		glog.Warningf("health monitor: volume %s recovered with %d publish path failure(s); retryPublishPaths will retry on the next sweep", volumeID, len(failed))
		return true
	}
	if unknownDevice || unreplaced > 0 {
		return true
	}

	glog.Infof("health monitor: volume %s successfully recovered", volumeID)
	return true
}
