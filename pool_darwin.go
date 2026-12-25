//go:build darwin

package avfoundation

import (
	"runtime"

	"github.com/go-macos/objc"
)

// pool opens an autorelease pool on the calling thread and returns the function
// that drains it, to be used as `defer pool()()`.
//
// A Go thread has no ambient pool, so whatever AVFoundation autoreleases outside
// one is never released and keeps its whole asset alive. Every function here
// that sends a message takes one. The goroutine stays pinned until the drain,
// for the reason [objc.AutoreleasePool] gives: a pool belongs to its thread.
func pool() (drain func()) {
	runtime.LockOSThread()
	p := objc.ClassID("NSAutoreleasePool").Send(objc.Sel("alloc")).Send(objc.Sel("init"))
	return func() {
		p.Send(objc.Sel("drain"))
		runtime.UnlockOSThread()
	}
}
