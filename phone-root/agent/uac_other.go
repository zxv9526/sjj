//go:build !windows

package main

import "errors"

func relaunchAsAdmin() error {
	return errors.New("not supported on non-windows")
}
