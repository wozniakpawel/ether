package app

import (
	"bytes"
	"testing"
)

func TestPlexMediaHash(t *testing.T) {
	data := make([]byte, 3*plexHashBlock)
	for i := range data {
		data[i] = byte(i / 1000)
	}
	// size + hex(sha1(first 64 KiB)) + hex(sha1(last 64 KiB)), hashed again.
	got, err := plexMediaHash(bytes.NewReader(data), int64(len(data)))
	if err != nil || got != "099bc06aece676e56b8ab6b3c74f797599f864c0" {
		t.Fatalf("hash = %q, %v", got, err)
	}
	data[len(data)/2]++ // between the two blocks
	if same, _ := plexMediaHash(bytes.NewReader(data), int64(len(data))); same != got {
		t.Fatal("bytes outside the sampled blocks changed the hash")
	}
	if _, err := plexMediaHash(bytes.NewReader(data[:100]), 100); err == nil {
		t.Fatal("a file smaller than one block was hashed")
	}
}
