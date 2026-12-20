//go:build !unix

package workflow

import (
	"context"
	"database/sql"
	"fmt"
)

func retentionBarrier(_ context.Context, _ *sql.DB, exclusive bool) (func(), error) {
	if exclusive {
		return nil, fmt.Errorf("%w: retention requires a cutover lock", ErrValidation)
	}
	return nil, nil //nolint:nilnil // retention not supported
}
