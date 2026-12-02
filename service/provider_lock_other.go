//go:build !linux

package service

import (
	"errors"
	"os"
)

func acquireProviderLock(string) (*os.File, error) {
	return nil, errors.New("provider coordinator requires Linux file locking")
}
