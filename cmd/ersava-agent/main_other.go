//go:build !linux

// Command ersava-agent runs on Linux servers only.
package main

import "log"

func main() { log.Fatal("ersava-agent runs on Linux servers only") }
