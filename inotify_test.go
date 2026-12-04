package gonotify

import (
	"context"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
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

	// instances of the earlier tests finish in the background
	waitFor(t, "inotify descriptors of the earlier tests are still open", func() bool {
		return countInotifyFds(t) == 0
	})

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
