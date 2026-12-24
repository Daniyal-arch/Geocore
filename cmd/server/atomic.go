package main

import "sync/atomic"

// atomicBool is a tiny wrapper so metrics can read the leader flag.
type atomicBool struct{ v atomic.Bool }

func (b *atomicBool) set(x bool) { b.v.Store(x) }
func (b *atomicBool) get() bool  { return b.v.Load() }
func (b *atomicBool) float() float64 {
	if b.v.Load() {
		return 1
	}
	return 0
}
