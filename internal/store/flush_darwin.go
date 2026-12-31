// SPDX-License-Identifier: MIT

package store

import (
	"os"

	"golang.org/x/sys/unix"
)

// flush puts f on disk before anything written after it. A barrier is enough
// for that and costs far less; a disk without one gets a full flush.
func flush(f *os.File) error {
	if _, err := unix.FcntlInt(f.Fd(), unix.F_BARRIERFSYNC, 0); err != nil {
		return f.Sync()
	}
	return nil
}
