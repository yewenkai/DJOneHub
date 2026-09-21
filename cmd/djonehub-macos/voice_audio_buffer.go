package main

import (
	"sync"
	"sync/atomic"
)

// pcmJitterBuffer decouples capture and playback callbacks that are driven by
// different hardware clocks. It deliberately re-primes after starvation so a
// short USB scheduling gap becomes silence instead of a repeated partial frame.
type pcmJitterBuffer struct {
	mu         sync.Mutex
	data       []byte
	read       int
	write      int
	used       int
	primeBytes int
	primed     bool
	dropped    atomic.Uint64
	starved    atomic.Uint64
}

func newPCMJitterBuffer(capacityBytes, primeBytes int) *pcmJitterBuffer {
	if capacityBytes < 2 {
		capacityBytes = 2
	}
	capacityBytes &^= 1
	if primeBytes < 0 {
		primeBytes = 0
	}
	if primeBytes > capacityBytes {
		primeBytes = capacityBytes
	}
	primeBytes &^= 1
	return &pcmJitterBuffer{data: make([]byte, capacityBytes), primeBytes: primeBytes}
}

func (b *pcmJitterBuffer) Write(input []byte) {
	input = input[:len(input)&^1]
	if len(input) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	available := len(b.data) - b.used
	if len(input) > available {
		b.dropped.Add(uint64(len(input) - available))
		input = input[:available&^1]
	}
	if len(input) == 0 {
		return
	}
	first := min(len(input), len(b.data)-b.write)
	copy(b.data[b.write:b.write+first], input[:first])
	copy(b.data, input[first:])
	b.write = (b.write + len(input)) % len(b.data)
	b.used += len(input)
	if !b.primed && b.used >= b.primeBytes {
		b.primed = true
	}
}

func (b *pcmJitterBuffer) Read(output []byte) bool {
	clear(output)
	requested := len(output) &^ 1
	if requested == 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.primed {
		return false
	}
	if b.used < requested {
		b.primed = false
		b.starved.Add(uint64(requested))
		return false
	}
	first := min(requested, len(b.data)-b.read)
	copy(output[:first], b.data[b.read:b.read+first])
	copy(output[first:requested], b.data[:requested-first])
	b.read = (b.read + requested) % len(b.data)
	b.used -= requested
	return true
}

func (b *pcmJitterBuffer) Reset() {
	b.mu.Lock()
	b.read = 0
	b.write = 0
	b.used = 0
	b.primed = false
	clear(b.data)
	b.mu.Unlock()
}

func (b *pcmJitterBuffer) DroppedFrames() uint64 {
	return b.dropped.Load() / 2
}

func (b *pcmJitterBuffer) StarvedFrames() uint64 {
	return b.starved.Load() / 2
}
