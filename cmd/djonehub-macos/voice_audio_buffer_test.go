package main

import (
	"bytes"
	"testing"
)

func TestPCMJitterBufferPrimesAndPreservesSamples(t *testing.T) {
	buffer := newPCMJitterBuffer(16, 8)
	buffer.Write([]byte{1, 0, 2, 0})
	output := bytes.Repeat([]byte{0xff}, 4)
	if buffer.Read(output) {
		t.Fatal("buffer reported ready before reaching the prime threshold")
	}
	if !bytes.Equal(output, make([]byte, 4)) {
		t.Fatalf("starved output = %v, want silence", output)
	}
	if buffer.StarvedFrames() != 0 {
		t.Fatalf("initial priming counted as starvation: %d", buffer.StarvedFrames())
	}

	buffer.Write([]byte{3, 0, 4, 0, 5, 0, 6, 0})
	if !buffer.Read(output) {
		t.Fatal("buffer remained starved after priming")
	}
	if !bytes.Equal(output, []byte{1, 0, 2, 0}) {
		t.Fatalf("output = %v", output)
	}
}

func TestPCMJitterBufferReprimesAfterStarvation(t *testing.T) {
	buffer := newPCMJitterBuffer(16, 4)
	buffer.Write([]byte{1, 0, 2, 0})
	output := make([]byte, 4)
	if !buffer.Read(output) {
		t.Fatal("primed buffer unexpectedly starved")
	}
	if buffer.Read(output) {
		t.Fatal("empty buffer unexpectedly returned audio")
	}
	buffer.Write([]byte{3, 0})
	if buffer.Read(output) {
		t.Fatal("buffer should wait for the prime threshold after starvation")
	}
	if buffer.StarvedFrames() == 0 {
		t.Fatal("starved frame counter did not advance")
	}
}

func TestPCMJitterBufferDropsOverflowWithoutCorruptingQueuedAudio(t *testing.T) {
	buffer := newPCMJitterBuffer(8, 2)
	buffer.Write([]byte{1, 0, 2, 0, 3, 0, 4, 0, 5, 0})
	output := make([]byte, 8)
	if !buffer.Read(output) {
		t.Fatal("full buffer unexpectedly starved")
	}
	if !bytes.Equal(output, []byte{1, 0, 2, 0, 3, 0, 4, 0}) {
		t.Fatalf("output = %v", output)
	}
	if buffer.DroppedFrames() != 1 {
		t.Fatalf("dropped frames = %d, want 1", buffer.DroppedFrames())
	}
}
