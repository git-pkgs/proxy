package gitcache

import (
	"errors"
	"fmt"
	"os"
)

// lockFile fails: WASI has no file locks, and no git to run under one.
func lockFile(path string) (*os.File, error) {
	return nil, fmt.Errorf("locking %s: %w", path, errors.ErrUnsupported)
}
