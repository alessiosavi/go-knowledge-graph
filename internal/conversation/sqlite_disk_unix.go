//go:build darwin || freebsd || linux

package conversation

import "golang.org/x/sys/unix"

func filesystemFreeBytes(path string) (int64, error) {
	var stats unix.Statfs_t
	if err := unix.Statfs(path, &stats); err != nil {
		return 0, err
	}
	return int64(stats.Bavail) * int64(stats.Bsize), nil
}
