package main

import (
	"errors"
	"io"
)

// runCheck reports damage in a store. It fails if it finds any.
func runCheck(args []string, stdout io.Writer) error {
	if _, err := parseCheckConfig(args, stdout); err != nil {
		return err
	}
	// Must not look like a check that found no damage
	return errors.New("check is not implemented yet")
}
