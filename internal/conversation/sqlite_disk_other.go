//go:build !darwin && !freebsd && !linux && !windows

package conversation

import (
	"fmt"
	"runtime"
)

func filesystemFreeBytes(string) (int64, error) {
	return 0, fmt.Errorf("conversation disk headroom is unavailable on %s", runtime.GOOS)
}
