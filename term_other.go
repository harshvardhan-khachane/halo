//go:build !windows

package main

import "time"

var start = time.Now()

func preciseNanos() int64 { return int64(time.Since(start)) }

func enableVT() {}
