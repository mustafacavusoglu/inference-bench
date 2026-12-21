//go:build !unix

package main

// cpuSeconds: no Getrusage on this platform (Windows), so the client CPU stays 0 and only the timer lag
// warns about a saturated client.
func cpuSeconds() float64 { return 0 }
