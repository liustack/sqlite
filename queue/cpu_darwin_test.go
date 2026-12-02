// Copyright (c) 2026 The liustack/sqlite Authors.
// SPDX-License-Identifier: MIT
// Use of this source code is governed by the MIT license in LICENSE at the
// root of this repository.

package queue

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

// rusageInfoV4 is struct rusage_info_v4 of <sys/resource.h>. Its times
// count ticks of mach_absolute_time: nanoseconds on an Intel Mac, 125/3
// nanoseconds on Apple silicon.
type rusageInfoV4 struct {
	uuid                 [16]byte
	userTime, systemTime uint64
	_                    [32]uint64 // ri_pkg_idle_wkups to ri_interval_max_phys_footprint
	runnableTime         uint64
}

// processWait is how long the threads of the process were ready to run and
// waited for a CPU so far, all of them together, as the system counts it
// (proc_pid_rusage, RUSAGE_INFO_V4).
func processWait() (time.Duration, error) {
	var ri rusageInfoV4
	var ru syscall.Rusage
	// proc_info(PROC_INFO_CALL_PIDRUSAGE, pid, RUSAGE_INFO_V4, 0, &ri, 0)
	if _, _, e := syscall.Syscall6(syscall.SYS_PROC_INFO, 9, uintptr(os.Getpid()), 4, 0, uintptr(unsafe.Pointer(&ri)), 0); e != 0 {
		return 0, e
	}
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, err
	}
	// The ticks in nanoseconds: the CPU time of the process in both.
	ticks := ri.userTime + ri.systemTime
	if ticks == 0 {
		return 0, nil
	}
	ns := float64(ru.Utime.Nano() + ru.Stime.Nano())
	return time.Duration(float64(ri.runnableTime) * ns / float64(ticks)), nil
}
