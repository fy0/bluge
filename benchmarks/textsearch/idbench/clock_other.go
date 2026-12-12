//go:build !windows

package main

import "time"

var origin = time.Now()

func nowNS() int64 { return time.Since(origin).Nanoseconds() }
