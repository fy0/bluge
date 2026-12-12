package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Go 1.24's monotonic clock on Windows can round short queries to zero.
var kernel = windows.NewLazySystemDLL("kernel32.dll")
var counter = kernel.NewProc("QueryPerformanceCounter")
var frequency = readCounter(kernel.NewProc("QueryPerformanceFrequency"))

func readCounter(proc *windows.LazyProc) int64 {
	var value int64
	if ok, _, err := proc.Call(uintptr(unsafe.Pointer(&value))); ok == 0 {
		panic(err)
	}
	return value
}

func nowMS() float64 { return float64(readCounter(counter)) * 1000 / float64(frequency) }
