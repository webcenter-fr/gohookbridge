package server

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/disaster37/go-raft/storage"
	"github.com/webcenter-fr/gohookbridge/internal/repository"
)

// loadAtRestKeeper loads the at-rest encryption key set. A StatefulSet
// deployment must supply one shared --at-rest-key-file (including at the
// initial replica count of 1): a pod-local generated key would make replicated
// records undecryptable after a scale-up. A local single-node dev deployment
// with no key file auto-generates one under the Raft directory (with a
// warning); production records are always encrypted.
//
// It returns the storage.Sealer interface (not the concrete *storage.AESGCMKeeper)
// so the disabled path returns an explicit nil interface rather than a typed nil
// pointer, which would be non-nil when stored in an interface and defeat the
// nil-sealer guards in repository.RaftStore.
func loadAtRestKeeper(keyFile string, replicas int, requireShared bool, raftDir string) (storage.Sealer, error) {
	if keyFile == "" {
		if requireShared {
			return nil, fmt.Errorf("--at-rest-key-file is required for StatefulSet deployments: every replica must use the same shared KEK")
		}
		if replicas > 1 {
			fmt.Fprintf(os.Stderr, "WARNING: at-rest encryption disabled on a multi-node deployment (set --at-rest-key-file)\n")
			return nil, nil
		}
		keyFile = filepath.Join(raftDir, "at-rest-key.json")
		if _, err := os.Stat(keyFile); os.IsNotExist(err) {
			if err := storage.GenerateKeyFile(keyFile); err != nil {
				return nil, fmt.Errorf("generate dev at-rest key: %w", err)
			}
			fmt.Fprintf(os.Stderr, "WARNING: generated a dev at-rest encryption key at %s; provision a real KEK in production\n", keyFile)
		}
	}
	keeper, err := storage.LoadAESGCMKeeper(keyFile, repository.AtRestAAD)
	if err != nil {
		return nil, fmt.Errorf("at-rest key file: %w", err)
	}
	return keeper, nil
}
