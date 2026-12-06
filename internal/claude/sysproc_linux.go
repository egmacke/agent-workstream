package claude

import "syscall"

// childAttr makes the ssh child die with the dashboard.
func childAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM} }
