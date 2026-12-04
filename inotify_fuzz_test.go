//go:build go1.18
// +build go1.18

package gonotify

import (
	"strings"
	"syscall"
	"testing"
)

// parseEvent must accept any bytes: it reports a record that is not whole, and it never reads
// outside of the buffer.
func FuzzParseEvent(f *testing.F) {
	for _, test := range parseEventTests() {
		f.Add(test.buf)
	}

	f.Fuzz(func(t *testing.T, buf []byte) {
		header, name, size, ok := parseEvent(buf)
		if !ok {
			return
		}

		if size < syscall.SizeofInotifyEvent || size > len(buf) {
			t.Fatalf("Size %d is out of range for a buffer of %d bytes", size, len(buf))
		}

		if size != syscall.SizeofInotifyEvent+int(header.Len) {
			t.Fatalf("Size %d does not match the name length %d", size, header.Len)
		}

		if len(name) > int(header.Len) || strings.HasSuffix(name, "\x00") {
			t.Fatalf("Wrong name %q for the name length %d", name, header.Len)
		}
	})
}
