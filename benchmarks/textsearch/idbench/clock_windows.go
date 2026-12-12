package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Go 1.24 on Windows can round very short queries to zero.
var kernel = windows.NewLazySystemDLL("kernel32.dll")
var counter = kernel.NewProc("QueryPerformanceCounter")
var frequency = readCounter(kernel.NewProc("QueryPerformanceFrequency"))
var origin = readCounter(counter)

func readCounter(proc *windows.LazyProc) int64 {
	var value int64
	if ok, _, err := proc.Call(uintptr(unsafe.Pointer(&value))); ok == 0 {
		panic(err)
	}
	return value
}

func nowNS() int64 {
	ticks := readCounter(counter) - origin
	return ticks/frequency*1e9 + ticks%frequency*1e9/frequency
}
