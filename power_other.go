//go:build !windows

package main

func keepAwake() func() { return func() {} }
