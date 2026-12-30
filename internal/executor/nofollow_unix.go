// SPDX-License-Identifier: MIT

//go:build !windows

package executor

import "syscall"

const oNoFollow = syscall.O_NOFOLLOW
