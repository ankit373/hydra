// SPDX-License-Identifier: MIT

package store

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// rename waits up to a second for a reader to finish: Windows refuses to
// replace a file that anyone has open.
func rename(from, to string) error {
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.Rename(from, to)
		busy := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
		if !busy || wait > 512*time.Millisecond {
			return err
		}
		time.Sleep(wait)
	}
}
