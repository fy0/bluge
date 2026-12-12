//go:build !windows

package main

import "time"

var origin = time.Now()

func nowMS() float64 { return float64(time.Since(origin)) / 1e6 }
