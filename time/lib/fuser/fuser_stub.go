//go:build !linux

package fuser

import "errors"

// ListPIDs is not supported on non-Linux platforms.
func ListPIDs(targetPath string) ([]int, error) {
	return nil, errors.New("fuser not supported on this platform")
}
