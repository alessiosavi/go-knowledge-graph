//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package llmusage

import (
	"errors"
	"os"
)

func tryLockFile(*os.File) (bool, error) { return false, errors.New("flock unavailable") }

func unlockFile(*os.File) error { return errors.New("flock unavailable") }

// LockOutput requires an operating system with flock support.
func LockOutput(*os.File) error { return errors.New("flock unavailable") }
