package gonotify

import (
	"context"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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
		{name: "WatchRemovedByWd", watch: true, then: func(i *Inotify, dir string, wd int) error {
			return i.RmWd(wd)
		}},
		{name: "WatchRemovedByPath", watch: true, then: func(i *Inotify, dir string, wd int) error {
			return i.RmWatch(dir)
		}},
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
