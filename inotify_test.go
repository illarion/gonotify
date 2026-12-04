package gonotify

import (
	"context"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestOpenClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := NewInotify(ctx)
	if err != nil {
		t.Error(err)
	}
}

func TestReadFromClosed(t *testing.T) {

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	i, err := NewInotify(ctx)
	if err != nil {
		t.Error(err)
	}

	cancel()

	select {
	case <-i.done:
	case <-time.After(5 * time.Second):
		t.Error("Inotify did not close")

		// output traces of all goroutines of the current program
		buf := make([]byte, 1<<16)
		n := runtime.Stack(buf, true)
		t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])
		return
	}

	_, err = i.Read()

	if err == nil {
		t.Error("Expected error, but got nil")
	}

}

func BenchmarkWatch(b *testing.B) {
	for x := 0; x < b.N; x++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := NewInotify(ctx)
		if err != nil {
			b.Error(err)
		}
		cancel()
	}
}

// countInotifyFds returns the number of inotify descriptors that this process holds.
func countInotifyFds(t *testing.T) int {
	fds, err := ioutil.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("/proc/self/fd is not available:", err)
	}

	count := 0
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err != nil {
			// the descriptor can be closed between ReadDir and Readlink
			continue
		}

		if target == "anon_inode:inotify" {
			count++
		}
	}

	return count
}

// waitNoInotifyFds waits until this process holds no inotify descriptor: the instances of the
// earlier tests finish in the background.
func waitNoInotifyFds(t *testing.T) {
	waitFor(t, "inotify descriptors of the earlier tests are still open", func() bool {
		return countInotifyFds(t) == 0
	})
}

// waitFor calls check until it returns true. It fails the test after 2 seconds.
func waitFor(t *testing.T, what string, check func() bool) {
	deadline := time.Now().Add(2 * time.Second)

	for !check() {
		if time.Now().After(deadline) {
			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Fatal("Timeout: " + what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// waitDone fails the test when done is not closed within 2 seconds.
func waitDone(t *testing.T, what string, done <-chan struct{}) {
	waitFor(t, what+" did not close", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}

// After the context is cancelled, Done() must close in each state of the watch list. At that
// moment the inotify descriptor is closed and the goroutines of the instance are finished.
func TestInotifyDoneAfterCancel(t *testing.T) {
	states := []struct {
		name  string
		watch bool
		// then runs after the watch is added
		then func(i *Inotify, dir string, wd int) error
	}{
		{name: "NoWatch"},
		{name: "OneWatch", watch: true},
		{name: "WatchRemovedByWd", watch: true, then: rmByWd},
		{name: "WatchRemovedByPath", watch: true, then: rmByPath},
		{name: "WatchedFolderRemoved", watch: true, then: func(i *Inotify, dir string, wd int) error {
			return os.Remove(dir)
		}},
		{name: "UnreadEvents", watch: true, then: func(i *Inotify, dir string, wd int) error {
			for x := 0; x < 10; x++ {
				err := ioutil.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d", x)), []byte("x"), 0644)
				if err != nil {
					return err
				}
			}

			return nil
		}},
	}

	waitNoInotifyFds(t)

	for _, state := range states {
		state := state

		t.Run(state.name, func(t *testing.T) {
			dir, err := ioutil.TempDir("", "TestInotifyDoneAfterCancel")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)

			goroutines := runtime.NumGoroutine()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			i, err := NewInotify(ctx)
			if err != nil {
				t.Fatal(err)
			}

			wd := 0
			if state.watch {
				wd, err = i.AddWatch(dir, IN_ALL_EVENTS)
				if err != nil {
					t.Fatal(err)
				}
			}

			if state.then != nil {
				err = state.then(i, dir, wd)
				if err != nil {
					t.Fatal(err)
				}
			}

			if fds := countInotifyFds(t); fds != 1 {
				t.Fatalf("Expected 1 inotify descriptor, but got %d", fds)
			}

			// let the reader goroutine block in the read of the descriptor
			time.Sleep(50 * time.Millisecond)

			cancel()
			waitDone(t, "Inotify", i.Done())

			if fds := countInotifyFds(t); fds != 0 {
				t.Errorf("Expected no inotify descriptor after Done, but got %d", fds)
			}

			waitFor(t, "goroutines of the instance are still running", func() bool {
				return runtime.NumGoroutine() <= goroutines
			})
		})
	}
}

// maxQueuedEvents returns the number of events that the queue of the kernel holds for one
// inotify instance.
func maxQueuedEvents(t *testing.T) int {
	data, err := ioutil.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	if err != nil {
		t.Skip("The limit of the inotify queue is not available:", err)
	}

	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}

	return limit
}

// writeFile creates the file path with one byte in it.
func writeFile(t *testing.T, path string) {
	err := ioutil.WriteFile(path, []byte("x"), 0644)
	if err != nil {
		t.Fatal(err)
	}
}

// openAndClose opens and closes path until a watch with IN_OPEN|IN_CLOSE_NOWRITE produced
// count events. The two events differ: the kernel merges only equal events that follow
// each other.
func openAndClose(t *testing.T, path string, count int) {
	for x := 0; x < count; x += 2 {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
}

// overflowQueue overflows the queue of the kernel for an inotify instance that watches path
// with IN_OPEN|IN_CLOSE_NOWRITE and that nobody reads.
func overflowQueue(t *testing.T, path string) {
	// Before the instance stops, it takes events out of the queue: at most one full read
	// buffer of events without a name, and the events that its channels and the two
	// goroutines of a watcher hold. The queue overflows for each number above that.
	const maxBufferedEvents = readBufferSize/syscall.SizeofInotifyEvent + 3*maxEvents

	openAndClose(t, path, maxQueuedEvents(t)+maxBufferedEvents)
}

// isOverflow returns true for the IN_Q_OVERFLOW event, and checks its fields.
func isOverflow(t *testing.T, event InotifyEvent) bool {
	if !event.Is(IN_Q_OVERFLOW) {
		return false
	}

	expected := InotifyEvent{Wd: -1, Mask: IN_Q_OVERFLOW}
	if event != expected {
		t.Errorf("Expected %#v, but got %#v", expected, event)
	}

	return true
}

// waitOverflow reads the channel of a watcher until the IN_Q_OVERFLOW event arrives.
func waitOverflow(t *testing.T, c <-chan FileEvent) {
	timeout := time.After(10 * time.Second)

	for {
		select {
		case event, ok := <-c:
			if !ok || event.Eof {
				t.Fatal("The watcher is closed, but no IN_Q_OVERFLOW event arrived")
			}

			if isOverflow(t, event.InotifyEvent) {
				return
			}
		case <-timeout:
			t.Fatal("Timeout: no IN_Q_OVERFLOW event after the queue overflowed")
		}
	}
}

// rawEvent returns the bytes of one inotify_event record, as the kernel writes it. The name is
// padded with NUL bytes to nameLen bytes.
func rawEvent(wd int32, mask uint32, cookie uint32, name string, nameLen int) []byte {
	header := inotifyEventHeader{Wd: wd, Mask: mask, Cookie: cookie, Len: uint32(nameLen)}

	record := make([]byte, syscall.SizeofInotifyEvent+nameLen)
	copy(record, header.bytes())
	copy(record[syscall.SizeofInotifyEvent:], name)

	return record
}

type parseEventTest struct {
	name   string
	buf    []byte
	ok     bool
	header inotifyEventHeader
	entry  string
	size   int
}

// parseEventTests returns the inputs of TestParseEvent. They are also the seeds of FuzzParseEvent.
func parseEventTests() []parseEventTest {
	named := rawEvent(3, IN_CREATE, 0, "file", 16)
	nameless := rawEvent(7, IN_DELETE_SELF, 0, "", 0)
	moved := rawEvent(1, IN_MOVED_TO, 42, "exactly-16-bytes", 16)

	// the name length is 0xffffffff: on a 32-bit platform the size of the record overflows int
	overflow := rawEvent(1, IN_CREATE, 0, "", 0)
	copy(overflow[12:], []byte{0xff, 0xff, 0xff, 0xff})

	return []parseEventTest{
		{name: "Empty", buf: []byte{}},
		{name: "PartOfHeader", buf: nameless[:syscall.SizeofInotifyEvent-1]},
		{name: "NoName", buf: nameless, ok: true,
			header: inotifyEventHeader{Wd: 7, Mask: IN_DELETE_SELF}, size: 16},
		{name: "PaddedName", buf: named, ok: true,
			header: inotifyEventHeader{Wd: 3, Mask: IN_CREATE, Len: 16}, entry: "file", size: 32},
		{name: "NameWithoutPadding", buf: moved, ok: true,
			header: inotifyEventHeader{Wd: 1, Mask: IN_MOVED_TO, Cookie: 42, Len: 16}, entry: "exactly-16-bytes", size: 32},
		{name: "OnlyFirstRecordIsParsed", buf: append(append([]byte{}, named...), nameless...), ok: true,
			header: inotifyEventHeader{Wd: 3, Mask: IN_CREATE, Len: 16}, entry: "file", size: 32},
		{name: "PartOfName", buf: named[:len(named)-1]},
		{name: "HeaderWithoutName", buf: named[:syscall.SizeofInotifyEvent]},
		{name: "NameLengthOverflow", buf: overflow},
	}
}

func TestParseEvent(t *testing.T) {
	for _, test := range parseEventTests() {
		t.Run(test.name, func(t *testing.T) {
			// a buffer of the exact length: a read past its end is an error for the race detector
			buf := make([]byte, len(test.buf))
			copy(buf, test.buf)

			header, entry, size, ok := parseEvent(buf)
			if ok != test.ok {
				t.Fatalf("Expected ok=%v, but got %v", test.ok, ok)
			}

			if !ok {
				return
			}

			if header != test.header {
				t.Errorf("Expected header %+v, but got %+v", test.header, header)
			}

			if entry != test.entry {
				t.Errorf("Expected name %q, but got %q", test.entry, entry)
			}

			if size != test.size {
				t.Errorf("Expected size %d, but got %d", test.size, size)
			}
		})
	}
}

// An event without a name takes 16 bytes. When it is the last event of a full read buffer, the
// decoder must not touch memory after the buffer. With the race detector such an access stops
// the program: "checkptr: converted pointer straddles multiple allocations".
func TestInotifyEventAtEndOfBuffer(t *testing.T) {
	const (
		// Events with a name of NAME_MAX characters. Only events without a name do not fill
		// the buffer: the default queue of the kernel holds 16384 events, the buffer 17408.
		subfolders = 850
		// events without a name that fill the rest of the buffer
		fillEvents = (maxEvents - subfolders) * (readBufferSize / maxEvents) / syscall.SizeofInotifyEvent
		// events without a name that stop the reader goroutine: more than its channel holds
		stopEvents = 2 * maxEvents
	)

	limit := maxQueuedEvents(t)
	if limit < stopEvents+subfolders+fillEvents {
		t.Skipf("The inotify queue holds %d events, which do not fill the read buffer", limit)
	}

	dir, err := ioutil.TempDir("", "TestInotifyEventAtEndOfBuffer")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	i, err := NewInotify(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_, err = i.AddWatch(dir, IN_CREATE|IN_OPEN|IN_CLOSE_NOWRITE)
	if err != nil {
		t.Fatal(err)
	}

	subfolder := func(x int) string {
		return fmt.Sprintf("%0*d", syscall.NAME_MAX, x)
	}

	// Nobody calls Read, so the reader goroutine stops when the channel of events is full.
	// From that moment the events stay in the queue of the kernel.
	// The events for the watched folder itself have no name.
	openAndClose(t, dir, stopEvents)
	waitFor(t, "the channel of events is not full", func() bool {
		return len(i.eventsOut) == cap(i.eventsOut)
	})
	// the reader can be between two reads at this moment; let it stop on the full channel
	time.Sleep(50 * time.Millisecond)

	for x := 0; x < subfolders; x++ {
		err = os.Mkdir(filepath.Join(dir, subfolder(x)), os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}
	}
	openAndClose(t, dir, fillEvents)

	// The next read of the reader goroutine fills the whole buffer. The event for the last
	// subfolder arrives only after the reader decoded that buffer to its end: the test creates
	// this subfolder when the read made room in the queue of the kernel.
	created := 0
	deadline := time.Now().Add(10 * time.Second)
	for created < subfolders+1 {
		if time.Now().After(deadline) {
			t.Fatalf("Timeout: received %d of %d IN_CREATE events", created, subfolders+1)
		}

		// ReadDeadline returns at the deadline, or earlier when it has maxEvents events
		events, err := i.ReadDeadline(time.Now().Add(50 * time.Millisecond))
		if err != nil {
			t.Fatalf("Received %d of %d IN_CREATE events, then: %v", created, subfolders+1, err)
		}

		for _, event := range events {
			if !event.Is(IN_CREATE) {
				continue
			}

			if event.EntryName != subfolder(created) {
				t.Fatalf("Expected IN_CREATE for subfolder %d, but got %v", created, event)
			}
			created++

			if created != subfolders {
				continue
			}

			err = os.Mkdir(filepath.Join(dir, subfolder(subfolders)), os.ModePerm)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}

// When the queue of the kernel overflows, events are lost. Inotify must tell this to the user
// with the IN_Q_OVERFLOW event, which belongs to no watch.
func TestInotifyQueueOverflow(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestInotifyQueueOverflow")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	i, err := NewInotify(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_, err = i.AddWatch(dir, IN_OPEN|IN_CLOSE_NOWRITE)
	if err != nil {
		t.Fatal(err)
	}

	overflowQueue(t, dir)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		events, err := i.ReadDeadline(time.Now().Add(50 * time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}

		for _, event := range events {
			if isOverflow(t, event) {
				return
			}
		}
	}

	t.Fatal("Timeout: no IN_Q_OVERFLOW event after the queue overflowed")
}

// rmWatch with tree removes the watch of a folder and the watches of the folders below it.
func TestInotifyRmWatchTree(t *testing.T) {
	skipWithoutFdinfo(t)

	dir, err := ioutil.TempDir("", "TestInotifyRmWatchTree")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	i, err := NewInotify(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// "ab" is not below "a", but its path starts with the path of "a"
	removed := []string{filepath.Join(dir, "a"), filepath.Join(dir, "a", "b"), filepath.Join(dir, "a", "b", "c")}
	kept := []string{dir, filepath.Join(dir, "ab")}

	for _, folder := range append(append([]string{}, kept...), removed...) {
		err = os.MkdirAll(folder, os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}

		_, err = i.AddWatch(folder, IN_CREATE)
		if err != nil {
			t.Fatal(err)
		}
	}

	err = i.rmWatch(filepath.Join(dir, "a"), true)
	if err != nil {
		t.Fatal(err)
	}

	for _, folder := range removed {
		if hasKernelWatch(t, folder) {
			t.Errorf("The watch on %s is not removed in the kernel", folder)
		}

		err = i.RmWatch(folder)
		if err == nil {
			t.Errorf("Inotify still has the watch on %s", folder)
		}
	}

	for _, folder := range kept {
		if !hasKernelWatch(t, folder) {
			t.Errorf("The watch on %s is removed", folder)
		}
	}
}

// After a watched folder is renamed, AddWatch with the new path returns the same watch
// descriptor. The old path then does not belong to the watch: RmWatch with the old path must
// not remove the watch.
func TestInotifyAddWatchAfterRename(t *testing.T) {
	skipWithoutFdinfo(t)

	dir, err := ioutil.TempDir("", "TestInotifyAddWatchAfterRename")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	i, err := NewInotify(ctx)
	if err != nil {
		t.Fatal(err)
	}

	folder := filepath.Join(dir, "folder")
	err = os.Mkdir(folder, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	wd, err := i.AddWatch(folder, IN_CREATE)
	if err != nil {
		t.Fatal(err)
	}

	renamed := filepath.Join(dir, "renamed")
	err = os.Rename(folder, renamed)
	if err != nil {
		t.Fatal(err)
	}

	second, err := i.AddWatch(renamed, IN_CREATE)
	if err != nil {
		t.Fatal(err)
	}

	if second != wd {
		t.Fatalf("Expected the watch descriptor %d for the renamed folder, but got %d", wd, second)
	}

	err = i.RmWatch(folder)
	if err == nil {
		t.Error("Expected an error for the old path")
	}

	if !hasKernelWatch(t, renamed) {
		t.Error("The watch is removed through the old path")
	}

	err = i.RmWatch(renamed)
	if err != nil {
		t.Error(err)
	}
}

// A path can get a new watch while an older watch still has this path: a watched folder was
// renamed, and a new folder got its name. RmWd for the older watch must not remove the path
// of the new watch.
func TestInotifyRmWdKeepsPathOfNewWatch(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestInotifyRmWdKeepsPathOfNewWatch")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	i, err := NewInotify(ctx)
	if err != nil {
		t.Fatal(err)
	}

	folder := filepath.Join(dir, "folder")
	err = os.Mkdir(folder, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	renamedWd, err := i.AddWatch(folder, IN_CREATE)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Rename(folder, filepath.Join(dir, "renamed"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(folder, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	wd, err := i.AddWatch(folder, IN_CREATE)
	if err != nil {
		t.Fatal(err)
	}

	if wd == renamedWd {
		t.Fatalf("Expected a new watch descriptor for the new folder, but got %d again", wd)
	}

	err = i.RmWd(renamedWd)
	if err != nil {
		t.Fatal(err)
	}

	err = i.RmWatch(folder)
	if err != nil {
		t.Errorf("The path of the new watch is lost: %v", err)
	}
}

func TestInotify(t *testing.T) {
	ctx := context.Background()

	dir, err := ioutil.TempDir("", "TestInotify")
	if err != nil {
		t.Error(err)
	}
	defer os.RemoveAll(dir)
	defer os.Remove(dir)

	t.Run("OpenFile", func(t *testing.T) {

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)
		if err != nil {
			t.Error(err)
		}

		i.AddWatch(dir, IN_ALL_EVENTS)

		f, err := os.OpenFile(filepath.Join(dir, "hz"), os.O_RDWR|os.O_CREATE, 0)
		if err != nil {
			t.Error(err)
		}
		f.Close()

		events, err := i.Read()

		if err != nil {
			t.Error(err)
		}

		event := events[0]

		if event.EntryName != "hz" {
			t.Error("Expected EntryName hz but got", event.EntryName)
		}

		if event.Path != filepath.Join(dir, "hz") {
			t.Error("Expected Path", filepath.Join(dir, "hz"), "but got", event.Path)
		}

		if event.Mask&IN_CREATE == 0 {
			t.Fail()
		}

		t.Logf("%#v", event)
	})

	t.Run("MultipleEvents", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)
		if err != nil {
			t.Error(err)
		}

		i.AddWatch(dir, IN_CLOSE_WRITE)

		for x := 0; x < 10; x++ {
			fileName := fmt.Sprintf("hz-%d", x)

			f, err := os.OpenFile(filepath.Join(dir, fileName), os.O_RDWR|os.O_CREATE, 0)
			if err != nil {
				t.Error(err)
			}
			f.Close()

			events, err := i.Read()

			if err != nil {
				t.Error(err)
			}

			event := events[0]

			if event.Mask&IN_CLOSE_WRITE == 0 {
				t.Error("Expected IN_CLOSE_WRITE event, but got", event.Mask)
			}

			if event.EntryName != fileName {
				t.Error("Expected event for file", fileName, "but got", event.EntryName)
			}

			if event.Path != filepath.Join(dir, fileName) {
				t.Error("Expected event for path", filepath.Join(dir, fileName), "but got", event.Path)
			}

			t.Logf("%#v", event)
		}
	})

	// This test should generate more events than the buffer passed to syscall.Read()
	// can handle. This is to test the buffer handling in the ReadDeadline() method.
	// The potential bug is that the buffer may contain patial event at the end of the buffer
	// and the next syscall.Read() will not be able to read the rest of the event.
	t.Run("MultipleEvents #2 - Reading leftover events", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)
		if err != nil {
			t.Error(err)
		}

		i.AddWatch(dir, IN_CLOSE_WRITE)

		// generate 2* maxEvents events with long filenames (in range from syscall.NAME_MAX-10 to syscall.NAME_MAX)
		for x := 0; x < 2*maxEvents; x++ {
			fileNameLen := syscall.NAME_MAX - 10 + x%10
			// make a filename with len = fileNameLen
			fileName := fmt.Sprintf("%s-%d", "hz", x)
			fileName = fmt.Sprintf("%s%s", fileName, strings.Repeat("a", fileNameLen-len(fileName)+1))

			f, err := os.OpenFile(filepath.Join(dir, fileName), os.O_RDWR|os.O_CREATE, 0)
			if err != nil {
				t.Error(err)
			}
			f.Close()
		}

		// read all events until the expected number of events is reached or the deadline is reached
		deadline := time.Now().Add(5 * time.Second)
		events := make([]InotifyEvent, 0, 2*maxEvents)
		for {
			portion, err := i.Read()

			if err != nil {
				t.Error(err)
			}

			events = append(events, portion...)

			if len(events) >= 2*maxEvents || time.Now().After(deadline) {
				break
			}

		}

		// check if all events were read
		if len(events) != 2*maxEvents {
			t.Errorf("Expected %d events, but got %d", 2*maxEvents, len(events))
		}

	})

	t.Run("SelfFolderEvent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)
		if err != nil {
			t.Error(err)
		}

		subdir := filepath.Join(dir, "subdir")
		err = os.Mkdir(subdir, os.ModePerm)
		if err != nil {
			t.Error(err)
		}

		i.AddWatch(subdir, IN_ALL_EVENTS)

		os.RemoveAll(subdir)

		events, err := i.Read()
		if err != nil {
			t.Error(err)
		}

		event := events[0]

		if event.EntryName != "" {
			t.Error("Expected empty EntryName for the watched folder itself, but got", event.EntryName)
		}

		if event.Path != subdir {
			t.Error("Expected Path", subdir, "but got", event.Path)
		}

		if event.Mask&IN_DELETE_SELF == 0 {
			t.Fail()
		}

		t.Logf("%#v", event)
	})

	t.Run("Bug #2 Inotify.Read() discards solo events", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)

		if err != nil {
			t.Error(err)
		}

		subdir := filepath.Join(dir, "subdir#2_1")
		err = os.Mkdir(subdir, os.ModePerm)
		if err != nil {
			t.Error(err)
		}

		i.AddWatch(subdir, IN_CREATE)

		fileName := "single-file.txt"

		f, err := os.OpenFile(filepath.Join(subdir, fileName), os.O_RDWR|os.O_CREATE, 0)
		if err != nil {
			t.Error(err)
		}
		f.Close()

		events, err := i.Read()

		if err != nil {
			t.Error(err)
		}

		expected := 1
		if len(events) != expected {
			t.Errorf("Length of read events is %d, but extected %d", len(events), expected)
		}

	})

	t.Run("Bug #2 Inotify.Read() discards solo events (case 2)", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)

		if err != nil {
			t.Error(err)
		}

		subdir := filepath.Join(dir, "subdir#2_2")
		err = os.Mkdir(subdir, os.ModePerm)
		if err != nil {
			t.Error(err)
		}

		fileName := "single-file.txt"
		fullPath := filepath.Join(subdir, fileName)

		f, err := os.OpenFile(fullPath, os.O_RDWR|os.O_CREATE, 0666)
		if err != nil {
			t.Error(err)
		}

		i.AddWatch(fullPath, IN_MODIFY)

		f.Write([]byte("Hello world\n"))
		f.Close()

		events, err := i.Read()

		if err != nil {
			t.Error(err)
		}

		expected := 1
		if len(events) != expected {

			for _, event := range events {
				fmt.Printf("Event %#v\n", event)
			}

			t.Errorf("Length of read events is %d, but extected %d", len(events), expected)
		}

	})

	t.Run("Bug #14 RmWd() never returns for unknown watch descriptor", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)
		if err != nil {
			t.Fatal(err)
		}

		result := make(chan error, 1)
		go func() {
			result <- i.RmWd(12345)
		}()

		select {
		case err := <-result:
			if err == nil {
				t.Error("Expected error, but got nil")
			}
		case <-time.After(1 * time.Second):
			t.Error("RmWd did not return")
		}
	})

	t.Run("Bug #14 RmWatch() never returns for unknown path", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		i, err := NewInotify(ctx)
		if err != nil {
			t.Fatal(err)
		}

		result := make(chan error, 1)
		go func() {
			result <- i.RmWatch(filepath.Join(dir, "not-watched"))
		}()

		select {
		case err := <-result:
			if err == nil {
				t.Error("Expected error, but got nil")
			}
		case <-time.After(1 * time.Second):
			t.Error("RmWatch did not return")
		}
	})
}

// newTestInotify returns an Inotify instance and an empty folder for one test. The returned
// function stops the instance and removes the folder.
func newTestInotify(t *testing.T) (*Inotify, string, func()) {
	dir, err := ioutil.TempDir("", "TestInotify")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := func() {
		cancel()
		os.RemoveAll(dir)
	}

	i, err := NewInotify(ctx)
	if err != nil {
		done()
		t.Fatal(err)
	}

	return i, dir, done
}

// childEvent returns the event that Inotify delivers for the entry name of the watched
// folder dir.
func childEvent(wd int, dir string, name string, mask uint32) InotifyEvent {
	return InotifyEvent{Wd: wd, EntryName: name, Path: filepath.Join(dir, name), Mask: mask}
}

// readEvents reads events of i until it has count events. It fails the test after 3 seconds.
func readEvents(t *testing.T, i *Inotify, count int) []InotifyEvent {
	var events []InotifyEvent

	deadline := time.Now().Add(3 * time.Second)
	for len(events) < count {
		if time.Now().After(deadline) {
			t.Fatalf("Timeout: expected %d events, but got %v", count, events)
		}

		// ReadDeadline returns at its deadline, so the deadline is short
		read, err := i.ReadDeadline(time.Now().Add(2 * time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, read...)
	}

	return events
}

// expectEvents fails the test when the next events of i are not the expected ones.
func expectEvents(t *testing.T, i *Inotify, expected ...InotifyEvent) {
	events := readEvents(t, i, len(expected))
	if !reflect.DeepEqual(events, expected) {
		t.Fatalf("Expected %v, but got %v", expected, events)
	}
}

// expectNoEvents fails the test when i has an event that is older than a new probe event.
// The kernel keeps the order of the events of one instance. So the probe event is the next
// event only when no other event waits.
func expectNoEvents(t *testing.T, i *Inotify) {
	dir, err := ioutil.TempDir("", "TestInotifyProbe")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	wd, err := i.AddWatch(dir, IN_CREATE)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(dir, "probe"))
	expectEvents(t, i, childEvent(wd, dir, "probe", IN_CREATE))

	err = i.RmWd(wd)
	if err != nil {
		t.Fatal(err)
	}
}

// expectNoWatch fails the test when Inotify still has the watch wd in its list.
func expectNoWatch(t *testing.T, i *Inotify, wd int) {
	err := i.RmWd(wd)

	// With the watch in its list, Inotify asks the kernel, and RmWd returns nil or the error
	// number of the kernel
	if _, fromKernel := err.(syscall.Errno); err == nil || fromKernel {
		t.Errorf("Inotify still has the watch %d: RmWd returned %v", wd, err)
	}
}

func rmByWd(i *Inotify, dir string, wd int) error {
	return i.RmWd(wd)
}

func rmByPath(i *Inotify, dir string, wd int) error {
	return i.RmWatch(dir)
}

// The events that Inotify delivers for the usual operations: each field of each event.
func TestInotifyEvents(t *testing.T) {
	t.Run("FileInWatchedFolder", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		wd, err := i.AddWatch(dir, IN_ALL_EVENTS)
		if err != nil {
			t.Fatal(err)
		}

		file := filepath.Join(dir, "f")
		event := func(mask uint32) InotifyEvent {
			return childEvent(wd, dir, "f", mask)
		}

		writeFile(t, file)
		expectEvents(t, i, event(IN_CREATE), event(IN_OPEN), event(IN_MODIFY), event(IN_CLOSE_WRITE))

		_, err = ioutil.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		expectEvents(t, i, event(IN_OPEN), event(IN_ACCESS), event(IN_CLOSE_NOWRITE))

		err = os.Chmod(file, 0600)
		if err != nil {
			t.Fatal(err)
		}
		expectEvents(t, i, event(IN_ATTRIB))

		err = os.Remove(file)
		if err != nil {
			t.Fatal(err)
		}
		expectEvents(t, i, event(IN_DELETE))
	})

	t.Run("SubfolderInWatchedFolder", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		wd, err := i.AddWatch(dir, IN_CREATE|IN_DELETE)
		if err != nil {
			t.Fatal(err)
		}

		sub := filepath.Join(dir, "sub")

		err = os.Mkdir(sub, os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}
		expectEvents(t, i, childEvent(wd, dir, "sub", IN_CREATE|IN_ISDIR))

		err = os.Remove(sub)
		if err != nil {
			t.Fatal(err)
		}
		expectEvents(t, i, childEvent(wd, dir, "sub", IN_DELETE|IN_ISDIR))
	})

	// IN_MOVED_FROM and IN_MOVED_TO of one rename have the same cookie, which is not 0.
	t.Run("RenameBetweenWatchedFolders", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		from := filepath.Join(dir, "from")
		to := filepath.Join(dir, "to")

		wds := make(map[string]int)
		for _, folder := range []string{from, to} {
			err := os.Mkdir(folder, os.ModePerm)
			if err != nil {
				t.Fatal(err)
			}

			wds[folder], err = i.AddWatch(folder, IN_MOVE)
			if err != nil {
				t.Fatal(err)
			}
		}

		writeFile(t, filepath.Join(from, "old"))

		err := os.Rename(filepath.Join(from, "old"), filepath.Join(to, "new"))
		if err != nil {
			t.Fatal(err)
		}

		events := readEvents(t, i, 2)
		cookie := events[0].Cookie
		if cookie == 0 {
			t.Errorf("Expected a cookie for a rename, but got 0")
		}

		movedFrom := childEvent(wds[from], from, "old", IN_MOVED_FROM)
		movedFrom.Cookie = cookie
		movedTo := childEvent(wds[to], to, "new", IN_MOVED_TO)
		movedTo.Cookie = cookie

		expected := []InotifyEvent{movedFrom, movedTo}
		if !reflect.DeepEqual(events, expected) {
			t.Errorf("Expected %v, but got %v", expected, events)
		}
	})

	// A watch on a file: the events have no name, and Path is the path of the file.
	t.Run("WatchedFile", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		file := filepath.Join(dir, "f")
		writeFile(t, file)

		wd, err := i.AddWatch(file, IN_MODIFY|IN_CLOSE_WRITE|IN_DELETE_SELF)
		if err != nil {
			t.Fatal(err)
		}

		event := func(mask uint32) InotifyEvent {
			return InotifyEvent{Wd: wd, Path: file, Mask: mask}
		}

		f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}

		_, err = f.Write([]byte("y"))
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		expectEvents(t, i, event(IN_MODIFY), event(IN_CLOSE_WRITE))

		err = os.Remove(file)
		if err != nil {
			t.Fatal(err)
		}
		expectEvents(t, i, event(IN_DELETE_SELF))

		// The kernel removed the watch and sent IN_IGNORED. Inotify does not deliver this
		// event: it removes the watch from its list
		expectNoEvents(t, i)
		expectNoWatch(t, i, wd)
	})

	// With IN_ONESHOT the kernel removes the watch after the first event.
	t.Run("OneShot", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		wd, err := i.AddWatch(dir, IN_CREATE|IN_ONESHOT)
		if err != nil {
			t.Fatal(err)
		}

		writeFile(t, filepath.Join(dir, "f1"))
		writeFile(t, filepath.Join(dir, "f2"))

		expectEvents(t, i, childEvent(wd, dir, "f1", IN_CREATE))
		expectNoEvents(t, i)
		expectNoWatch(t, i, wd)
	})

	// A second AddWatch for one path returns the same watch descriptor. It replaces the mask,
	// or it adds to the mask with IN_MASK_ADD.
	t.Run("SecondAddWatch", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		wd, err := i.AddWatch(dir, IN_CREATE)
		if err != nil {
			t.Fatal(err)
		}

		file := filepath.Join(dir, "f")
		createAndRemove := func() {
			writeFile(t, file)

			err := os.Remove(file)
			if err != nil {
				t.Fatal(err)
			}
		}

		second, err := i.AddWatch(dir, IN_DELETE)
		if err != nil {
			t.Fatal(err)
		}

		if second != wd {
			t.Errorf("Expected the watch descriptor %d, but got %d", wd, second)
		}

		createAndRemove()
		expectEvents(t, i, childEvent(wd, dir, "f", IN_DELETE))

		_, err = i.AddWatch(dir, IN_CREATE|IN_MASK_ADD)
		if err != nil {
			t.Fatal(err)
		}

		createAndRemove()
		expectEvents(t, i, childEvent(wd, dir, "f", IN_CREATE), childEvent(wd, dir, "f", IN_DELETE))
	})

	t.Run("AddWatchForMissingPath", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		_, err := i.AddWatch(filepath.Join(dir, "missing"), IN_ALL_EVENTS)
		if !os.IsNotExist(err) {
			t.Errorf("Expected a not-exist error, but got: %v", err)
		}
	})

	// After RmWd and after RmWatch the kernel has no watch, no events arrive, and a second
	// removal is an error.
	t.Run("RemovedWatch", func(t *testing.T) {
		removals := []struct {
			name   string
			remove func(i *Inotify, dir string, wd int) error
		}{
			{"RmWd", rmByWd},
			{"RmWatch", rmByPath},
		}

		for _, removal := range removals {
			remove := removal.remove

			t.Run(removal.name, func(t *testing.T) {
				skipWithoutFdinfo(t)

				i, dir, done := newTestInotify(t)
				defer done()

				wd, err := i.AddWatch(dir, IN_CREATE)
				if err != nil {
					t.Fatal(err)
				}

				err = remove(i, dir, wd)
				if err != nil {
					t.Fatal(err)
				}

				if hasKernelWatch(t, dir) {
					t.Error("The watch is not removed in the kernel")
				}

				writeFile(t, filepath.Join(dir, "f"))
				expectNoEvents(t, i)

				err = remove(i, dir, wd)
				if err == nil {
					t.Error("Expected an error for the second removal")
				}
			})
		}
	})

	t.Run("ReadDeadline", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		defer done()

		wd, err := i.AddWatch(dir, IN_CREATE)
		if err != nil {
			t.Fatal(err)
		}

		// a deadline in the past: ReadDeadline returns at once, without events
		events, err := i.ReadDeadline(time.Now().Add(-time.Second))
		if err != nil || len(events) != 0 {
			t.Errorf("Expected no events and no error, but got %v, %v", events, err)
		}

		writeFile(t, filepath.Join(dir, "f"))

		// ReadDeadline waits until the deadline, also when it has an event
		start := time.Now()
		events, err = i.ReadDeadline(start.Add(100 * time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}

		if time.Since(start) < 100*time.Millisecond {
			t.Errorf("ReadDeadline returned %v before its deadline", time.Since(start))
		}

		// on a slow machine the event can arrive after the deadline
		if len(events) == 0 {
			events = readEvents(t, i, 1)
		}

		expected := []InotifyEvent{childEvent(wd, dir, "f", IN_CREATE)}
		if !reflect.DeepEqual(events, expected) {
			t.Errorf("Expected %v, but got %v", expected, events)
		}

		done()

		_, err = i.ReadDeadline(time.Now().Add(time.Second))
		if err == nil {
			t.Error("Expected an error after the context is cancelled")
		}
	})

	t.Run("CallsAfterCancel", func(t *testing.T) {
		i, dir, done := newTestInotify(t)
		done()
		waitDone(t, "Inotify", i.Done())

		_, err := i.AddWatch(dir, IN_CREATE)
		if err == nil {
			t.Error("Expected an error from AddWatch")
		}

		err = i.RmWd(1)
		if err == nil {
			t.Error("Expected an error from RmWd")
		}

		err = i.RmWatch(dir)
		if err == nil {
			t.Error("Expected an error from RmWatch")
		}
	})
}

// readsBeforeError is the count of reads of an inotify descriptor that work before each
// next read fails with readError. With a negative count no read fails.
var readsBeforeError int32 = -1

var readError = errors.New("read failed")

func init() {
	readFile = func(file *os.File, buf []byte) (int, error) {
		left := atomic.LoadInt32(&readsBeforeError)
		if left == 0 {
			return 0, readError
		}

		if left > 0 {
			atomic.AddInt32(&readsBeforeError, -1)
		}

		return file.Read(buf)
	}
}

// When the read of the inotify descriptor fails, Read returns the error after the events
// that were read before it. The watchers deliver these events, send an event with Eof, close
// their channel and release their inotify instance.
//
// A watcher that drops the events before the error fails the case AfterOneEvent only when
// Read returns the event and the error in one call. This is the usual schedule, but not
// each one.
func TestReadError(t *testing.T) {
	defer atomic.StoreInt32(&readsBeforeError, -1)

	// limitReads makes each read fail after the given count of reads that work.
	limitReads := func(t *testing.T, reads int32) {
		// no reader goroutine of an earlier instance counts its reads now
		waitNoInotifyFds(t)
		atomic.StoreInt32(&readsBeforeError, reads)
	}

	expectEof := func(t *testing.T, c <-chan FileEvent) {
		select {
		case event, ok := <-c:
			if !ok || !event.Eof {
				t.Fatalf("Expected an event with Eof, but got %v (channel is open: %v)", event, ok)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Timeout: no event with Eof")
		}

		select {
		case event, ok := <-c:
			if ok {
				t.Errorf("Expected a closed channel after Eof, but got %v", event)
			}
		case <-time.After(3 * time.Second):
			t.Error("Timeout: the channel is not closed after Eof")
		}
	}

	tests := []struct {
		name string
		// reads is the count of reads that work, 0 or 1: each subtest creates one file at most
		reads int32
	}{
		{"AtTheFirstRead", 0},
		{"AfterOneEvent", 1},
	}

	for _, test := range tests {
		reads := test.reads

		t.Run(test.name, func(t *testing.T) {
			t.Run("Inotify", func(t *testing.T) {
				limitReads(t, reads)

				i, dir, done := newTestInotify(t)
				defer done()

				// Read must not block the test when the error does not arrive
				timer := time.AfterFunc(3*time.Second, done)
				defer timer.Stop()

				wd, err := i.AddWatch(dir, IN_CREATE)
				if err != nil {
					t.Fatal(err)
				}

				var expected []InotifyEvent
				if reads > 0 {
					writeFile(t, filepath.Join(dir, "f"))
					expected = append(expected, childEvent(wd, dir, "f", IN_CREATE))
				}

				var events []InotifyEvent
				for err == nil {
					var read []InotifyEvent
					read, err = i.Read()
					events = append(events, read...)
				}

				if err != readError {
					t.Errorf("Expected the error of the read, but got: %v", err)
				}

				if !reflect.DeepEqual(events, expected) {
					t.Errorf("Expected %v before the error, but got %v", expected, events)
				}

				_, err = i.Read()
				if err == nil || err == readError {
					t.Errorf("Expected another error from the next Read, but got: %v", err)
				}

				// Inotify does not own its context: the caller releases the instance
				done()
				waitDone(t, "Inotify", i.Done())
			})

			t.Run("DirWatcher", func(t *testing.T) {
				dir, err := ioutil.TempDir("", "TestReadError")
				if err != nil {
					t.Fatal(err)
				}
				defer os.RemoveAll(dir)

				limitReads(t, reads)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
				if err != nil {
					t.Fatal(err)
				}

				if reads > 0 {
					file := filepath.Join(dir, "f")
					writeFile(t, file)
					expectEvent(t, dw.C, IN_CREATE, file)
				}
				expectEof(t, dw.C)

				// the context is not cancelled: DirWatcher itself releases its inotify instance
				waitDone(t, "DirWatcher", dw.Done())
			})

			t.Run("FileWatcher", func(t *testing.T) {
				dir, err := ioutil.TempDir("", "TestReadError")
				if err != nil {
					t.Fatal(err)
				}
				defer os.RemoveAll(dir)

				limitReads(t, reads)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				file := filepath.Join(dir, "f")

				fw, err := NewFileWatcher(ctx, IN_CREATE, file)
				if err != nil {
					t.Fatal(err)
				}

				if reads > 0 {
					writeFile(t, file)
					expectEvent(t, fw.C, IN_CREATE, file)
				}
				expectEof(t, fw.C)

				// the context is not cancelled: FileWatcher itself releases its inotify instance
				waitDone(t, "FileWatcher", fw.Done())
			})
		})
	}
}
