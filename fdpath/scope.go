// Copyright 2025-2026 Malformed C.
// SPDX-License-Identifier: Apache-2.0

package fdpath

import (
	"errors"
	"io"

	"github.com/apsis-io/velocity/ownership"
)

func ownCloser(scope *ownership.Scope, c io.Closer) error {
	if err := scope.OwnCloser(c); err != nil {
		return errors.Join(err, c.Close())
	}

	return nil
}
