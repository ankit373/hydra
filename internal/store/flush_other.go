// SPDX-License-Identifier: MIT

//go:build !darwin

package store

import "os"

func flush(f *os.File) error { return f.Sync() }
