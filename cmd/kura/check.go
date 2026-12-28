package main

import (
	"context"
	"errors"
	"io"
)

// runCheck reports damage in a store. It fails if it finds any, or if ctx is done
// before it has looked at everything.
func runCheck(_ context.Context, args []string, stdout io.Writer) error {
	if _, err := parseCheckConfig(args, stdout); err != nil {
		return err
	}
	// Must not look like a check that found no damage
	return errors.New("check is not implemented yet")
}
