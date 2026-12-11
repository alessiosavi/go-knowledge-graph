//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package main

import (
	"fmt"
	"os"
	"runtime"
)

func tryAgentStateLock(*os.File) error {
	return fmt.Errorf("exclusive conversation database locking is unavailable on %s", runtime.GOOS)
}
