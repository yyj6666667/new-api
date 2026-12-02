//go:build linux

package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderCoordinatorFileLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.lock")
	first, err := acquireProviderLock(path)
	require.NoError(t, err)
	_, err = acquireProviderLock(path)
	require.Error(t, err)
	require.NoError(t, first.Close())
	next, err := acquireProviderLock(path)
	require.NoError(t, err)
	require.NoError(t, next.Close())
	require.NoError(t, os.Symlink(path, path+"-link"))
	_, err = acquireProviderLock(path + "-link")
	require.Error(t, err)
	require.NoError(t, os.Chmod(path, 0644))
	_, err = acquireProviderLock(path)
	require.Error(t, err)
}
