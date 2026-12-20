//go:build unix

package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var retentionFlock = syscall.Flock

// Lock the real containing directory. A recreated WAL or an unlinked
// sidecar is not a stable lock object. Never open/close another descriptor
// for the database inode (POSIX record locks). Activation requires a
// dedicated, quiescent directory and no hard links or live file moves.
func retentionBarrier(ctx context.Context, db *sql.DB, exclusive bool) (func(), error) {
	return lockRetentionDirectory(ctx, db, exclusive, retentionFlock)
}

func lockRetentionDirectory(ctx context.Context, db *sql.DB, exclusive bool, flock func(int, int) error) (func(), error) {
	var path string
	if err := db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		if !exclusive {
			return nil, nil //nolint:nilnil // the feature check still refuses an opted-in store
		}
		return nil, classifyTxErr("retention path", err)
	}
	if path == "" {
		if exclusive {
			return nil, fmt.Errorf("%w: retention requires a file", ErrValidation)
		}
		return nil, nil //nolint:nilnil // memory stores cannot opt in
	}
	dir, err := os.Open(filepath.Dir(path)) //nolint:gosec // sqlite's resolved main database directory
	if err != nil {
		if !exclusive {
			return nil, nil //nolint:nilnil // only opted-in stores require a barrier
		}
		return nil, fmt.Errorf("%w: retention directory: %w", ErrIO, err)
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err = flock(int(dir.Fd()), mode|syscall.LOCK_NB); err != nil {
		_ = dir.Close() //nolint:errcheck // failed barrier
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%w: retention cutover: %w", ErrBusy, err)
		}
		if !exclusive {
			return nil, nil //nolint:nilnil // unsupported filesystem, feature check follows
		}
		return nil, fmt.Errorf("%w: retention lock: %w", ErrIO, err)
	}
	return func() { _ = dir.Close() }, nil //nolint:errcheck // release the shared or exclusive lock
}
