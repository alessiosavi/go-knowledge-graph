package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

var errAgentStateLocked = errors.New("stop gkg serve and wait for any active purge before retrying")

// Keep the lock file in place after closing it. Removing it allows two
// processes to lock different files while using the same database.
func lockAgentState(path conversation.SQLitePath) (*os.File, error) {
	lockPath := path.String() + ".lock"
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open conversation database lock: %w", err)
	}
	if err := tryAgentStateLock(file); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock conversation database %s: %w", lockPath, err)
	}
	return file, nil
}
