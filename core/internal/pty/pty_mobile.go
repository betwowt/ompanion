//go:build ios || android

package pty

import (
	"fmt"
	"runtime"
)

// start fails: phones run no local processes.
func start(_ []string, _ string, _ []string, _ string, _, _ int) (PTY, error) {
	return nil, fmt.Errorf("local PTYs are not available on %s", runtime.GOOS)
}

func ended(error) bool { return false }
