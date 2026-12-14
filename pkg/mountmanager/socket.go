package mountmanager

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
)

// LocalSocketPath returns the unix socket path used to communicate with the weed mount process.
// The baseDir parameter should be the directory where sockets are stored (e.g., derived from mountEndpoint).
// Uses SHA256 hash (first 16 hex chars = 64 bits) to minimize collision risk.
func LocalSocketPath(baseDir, volumeID string) string {
	if baseDir == "" {
		baseDir = DefaultSocketDir
	}
	h := sha256.Sum256([]byte(volumeID))
	return LocalSocketPathForHash(baseDir, hex.EncodeToString(h[:]))
}

// MountRootsPath returns the file in which the node plugin records where pods
// mount the volume, read by the weed mount (-winfspMountRoots, Windows).
func MountRootsPath(baseDir, volumeID string) string {
	return strings.TrimSuffix(LocalSocketPath(baseDir, volumeID), ".sock") + ".roots.json"
}

// LocalSocketPathForHash returns LocalSocketPath for the volume whose
// hex-encoded SHA256 is volumeHash, such as a cache directory name.
func LocalSocketPathForHash(baseDir, volumeHash string) string {
	if baseDir == "" {
		baseDir = DefaultSocketDir
	}
	return filepath.Join(baseDir, fmt.Sprintf("seaweedfs-mount-%s.sock", volumeHash[:16])) // 16 hex chars = 64 bits
}

// HandoverSocketPath returns the unix socket on which a weed mount that
// listens on localSocket answers a new weed mount that wants to take its
// mount over. It is the local socket with ".handover.sock" for ".sock".
func HandoverSocketPath(localSocket string) string {
	return strings.TrimSuffix(localSocket, ".sock") + ".handover.sock"
}
