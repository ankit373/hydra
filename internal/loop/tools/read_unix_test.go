// SPDX-License-Identifier: MIT

//go:build !windows

package tools

import (
	"context"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRead_RefusesFIFO(t *testing.T) {
	env := testEnv(t)
	if err := syscall.Mkfifo(filepath.Join(env.Dir, "p"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := args(t, "path", "p")
	done := make(chan error, 1)
	go func() {
		_, err := Read(env).Call(context.Background(), in)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("err = %v, want a not a regular file refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read blocked on a FIFO")
	}
}

func TestEdit_RefusesFIFO(t *testing.T) {
	env := editEnv(t)
	if err := syscall.Mkfifo(filepath.Join(env.Dir, "p"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := editArgs(t, "p", "a", "b")
	done := make(chan error, 1)
	go func() {
		_, err := Edit(env).Call(context.Background(), in)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("err = %v, want a not a regular file refusal", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("edit blocked on a FIFO")
	}
}
