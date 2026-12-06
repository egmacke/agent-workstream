//go:build !linux

package claude

import "syscall"

// childAttr: no parent-death signal outside Linux; Close ends the child.
func childAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{} }
