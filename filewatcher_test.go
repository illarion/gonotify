package gonotify

import (
	"context"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestFileWatcher(t *testing.T) {

	ctx := context.Background()

	dir, err := ioutil.TempDir("", "TestFileWatcher")
	if err != nil {
		t.Error(err)
	}
	defer os.RemoveAll(dir)
	defer os.Remove(dir)

	t.Run("Simple", func(t *testing.T) {

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		f1 := filepath.Join(dir, "/dir1/foo")
		f2 := filepath.Join(dir, "/dir2/bar")

		os.MkdirAll(filepath.Dir(f1), os.ModePerm)
		os.MkdirAll(filepath.Dir(f2), os.ModePerm)

		fw, err := NewFileWatcher(ctx, IN_ALL_EVENTS, f1, f2)
		if err != nil {
			t.Error(err)
		}

		{
			f, err := os.OpenFile(f1, os.O_RDWR|os.O_CREATE, 0)
			if err != nil {
				t.Error(err)
			}
			f.Close()
		}

		{
			f, err := os.OpenFile(f2, os.O_RDWR|os.O_CREATE, 0)
			if err != nil {
				t.Error(err)
			}
			f.Close()
		}

		// 3 events per file
		for _, file := range []string{f1, f2} {
			expectEvent(t, fw.C, IN_CREATE, file)
			expectEvent(t, fw.C, IN_OPEN, file)
			expectEvent(t, fw.C, IN_CLOSE_WRITE, file)
		}

		cancel()

		select {
		case <-fw.Done():
		case <-time.After(5 * time.Second):

			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("FileWatcher did not close")
		}

	})

	t.Run("ClosedFileWatcherWithNotConsumedEvents", func(t *testing.T) {

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		f1 := filepath.Join(dir, "/dir1/foo1")
		f2 := filepath.Join(dir, "/dir2/bar2")

		os.MkdirAll(filepath.Dir(f1), os.ModePerm)
		os.MkdirAll(filepath.Dir(f2), os.ModePerm)

		fw, err := NewFileWatcher(ctx, IN_ALL_EVENTS, f1, f2)
		if err != nil {
			t.Error(err)
		}

		{
			f, err := os.OpenFile(f1, os.O_RDWR|os.O_CREATE, 0)
			if err != nil {
				t.Error(err)
			}
			f.Close()
		}

		{
			f, err := os.OpenFile(f2, os.O_RDWR|os.O_CREATE, 0)
			if err != nil {
				t.Error(err)
			}
			f.Close()
		}

		cancel() // close the FileWatcher, but not consume all events
		// the FileWatcher should close and the events should be discarded,
		// so that fw.Done() should be closed very soon

		select {
		case <-fw.Done():
		case <-time.After(5 * time.Second):

			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("FileWatcher did not close")
		}

	})

	t.Run("ClosedFileWatcherHasClosedChannel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		fw, err := NewFileWatcher(ctx, IN_ALL_EVENTS, filepath.Join(dir, "foo"))
		if err != nil {
			t.Error(err)
		}

		// the test must not end before the goroutine: it writes to the log of the test
		var wg sync.WaitGroup
		defer wg.Wait()

		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range fw.C {
				t.Logf("Event received: %v", e)
			}
		}()

		cancel()

		select {
		case <-fw.Done():
		case <-time.After(5 * time.Second):

			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("FileWatcher did not close")
		}

	})

	t.Run("OnlyListedFiles", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		listed := filepath.Join(dir, "listed")

		fw, err := NewFileWatcher(ctx, IN_CREATE, listed)
		if err != nil {
			t.Fatal(err)
		}

		// the two files are in one folder, so the kernel sends an event for each of them
		writeFile(t, filepath.Join(dir, "other"))
		writeFile(t, listed)
		expectEvent(t, fw.C, IN_CREATE, listed)

		cancel()
		waitDone(t, "FileWatcher", fw.Done())
	})

	// A listed path that is not clean must get the events of its file. The Path of the
	// events is the clean form of the listed path.
	t.Run("ListedPathIsNotClean", func(t *testing.T) {
		err := os.MkdirAll(filepath.Join(dir, "sub"), os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}

		tests := []struct {
			name   string
			listed string
		}{
			{"Dot", dir + "/./dot"},
			{"DoubleSeparator", dir + "//double"},
			{"DotDot", dir + "/sub/../dotdot"},
			{"TrailingSeparator", dir + "/trailing/"},
		}

		for _, test := range tests {
			test := test

			t.Run(test.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()

				fw, err := NewFileWatcher(ctx, IN_CREATE, test.listed)
				if err != nil {
					t.Fatal(err)
				}

				file := filepath.Clean(test.listed)
				writeFile(t, file)
				expectEvent(t, fw.C, IN_CREATE, file)

				cancel()
				waitDone(t, "FileWatcher", fw.Done())
			})
		}
	})

	// One folder can have two paths, here through a symbolic link. Inotify keeps one path for
	// the folder. The events of each listed file must arrive, with the listed path of that file.
	t.Run("TwoPathsOfOneFolder", func(t *testing.T) {
		folder := filepath.Join(dir, "folder")
		err := os.Mkdir(folder, os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}

		link := filepath.Join(dir, "link")
		err = os.Symlink(folder, link)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		first := filepath.Join(folder, "first")
		second := filepath.Join(link, "second")

		fw, err := NewFileWatcher(ctx, IN_CREATE, first, second)
		if err != nil {
			t.Fatal(err)
		}

		writeFile(t, first)
		expectEvent(t, fw.C, IN_CREATE, first)

		writeFile(t, second)
		expectEvent(t, fw.C, IN_CREATE, second)

		cancel()
		waitDone(t, "FileWatcher", fw.Done())
	})

	// NewFileWatcher must return an error for a listed path that it cannot watch, and it must
	// not leave an inotify instance behind.
	t.Run("Error", func(t *testing.T) {
		tests := []struct {
			name   string
			listed string
			// isExpected reports if the error is the expected one. It is nil for each error
			isExpected func(err error) bool
		}{
			{name: "FolderOfListedFileIsMissing", listed: filepath.Join(dir, "missing", "file"), isExpected: os.IsNotExist},
			{name: "EmptyPath", listed: ""},
		}

		for _, test := range tests {
			test := test

			t.Run(test.name, func(t *testing.T) {
				waitNoInotifyFds(t)

				// the context is not cancelled: NewFileWatcher itself must close the instance
				fw, err := NewFileWatcher(context.Background(), IN_CREATE, filepath.Join(dir, "exists"), test.listed)
				if err == nil {
					t.Fatalf("Expected an error, but got FileWatcher %v", fw)
				}

				if test.isExpected != nil && !test.isExpected(err) {
					t.Errorf("Unexpected error: %v", err)
				}

				if fds := countInotifyFds(t); fds != 0 {
					t.Errorf("Expected no inotify descriptor after the error, but got %d", fds)
				}
			})
		}
	})

	t.Run("QueueOverflow", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		file := filepath.Join(dir, "overflow")
		err := ioutil.WriteFile(file, []byte("x"), 0644)
		if err != nil {
			t.Fatal(err)
		}

		fw, err := NewFileWatcher(ctx, IN_OPEN|IN_CLOSE_NOWRITE, file)
		if err != nil {
			t.Fatal(err)
		}

		overflowQueue(t, file)
		waitOverflow(t, fw.C)

		cancel()
		waitDone(t, "FileWatcher", fw.Done())
	})

	t.Run("DoneAfterCancelWithoutFiles", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		fw, err := NewFileWatcher(ctx, IN_ALL_EVENTS)
		if err != nil {
			t.Fatal(err)
		}

		// let the reader goroutine block in the read of the descriptor
		time.Sleep(50 * time.Millisecond)

		cancel()
		waitDone(t, "FileWatcher", fw.Done())
	})

}
