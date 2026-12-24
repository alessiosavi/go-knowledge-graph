//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package llmusage

import (
	"os"

	"golang.org/x/sys/unix"
)

func tryLockFile(f *os.File) (bool, error) {
	err := LockOutput(f)
	if err == unix.EWOULDBLOCK || err == unix.EINTR {
		return false, nil
	}
	return err == nil, err
}

func unlockFile(f *os.File) error {
	return flock(f, unix.LOCK_UN)
}

// LockOutput takes a nonblocking exclusive lock until the output file is closed.
func LockOutput(f *os.File) error { return flock(f, unix.LOCK_EX|unix.LOCK_NB) }

func flock(f *os.File, operation int) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var lockErr error
	if err := raw.Control(func(fd uintptr) { lockErr = unix.Flock(int(fd), operation) }); err != nil {
		return err
	}
	return lockErr
}
