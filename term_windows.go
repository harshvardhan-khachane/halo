//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

// enableVT turns on ANSI escape handling in classic Windows consoles.
func enableVT() {
	k := syscall.NewLazyDLL("kernel32.dll")
	get, set := k.NewProc("GetConsoleMode"), k.NewProc("SetConsoleMode")
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		var mode uint32
		h := f.Fd()
		if r, _, _ := get.Call(h, uintptr(unsafe.Pointer(&mode))); r == 0 {
			continue
		}
		set.Call(h, uintptr(mode|0x0004))
	}
}

var qpc, qpf = syscall.NewLazyDLL("kernel32.dll").NewProc("QueryPerformanceCounter"),
	syscall.NewLazyDLL("kernel32.dll").NewProc("QueryPerformanceFrequency")

// preciseNanos reads the high-resolution performance counter; Go's own
// clock on Windows only ticks every 0.5–15.6 ms.
func preciseNanos() int64 {
	var c, f int64
	qpc.Call(uintptr(unsafe.Pointer(&c)))
	qpf.Call(uintptr(unsafe.Pointer(&f)))
	if f == 0 {
		return 0
	}
	return c/f*1e9 + c%f*1e9/f
}
