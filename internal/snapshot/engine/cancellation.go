//go:build linux || darwin

package engine

import (
	"context"
	"errors"
)

func onlyCanceled(err error) bool {
	if err == nil {
		return false
	}

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}

		for _, cause := range causes {
			if !onlyCanceled(cause) {
				return false
			}
		}

		return true
	}

	if cause := errors.Unwrap(err); cause != nil {
		return onlyCanceled(cause)
	}

	return errors.Is(err, context.Canceled)
}
