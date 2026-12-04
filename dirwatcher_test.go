package gonotify

import (
	"context"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// skipWithoutFdinfo skips the test when it cannot read the watches of this process.
func skipWithoutFdinfo(t *testing.T) {
	if _, err := os.Stat("/proc/self/fdinfo"); err != nil {
		t.Skip("/proc/self/fdinfo is not available:", err)
	}
}

// kernelWatchMask returns the mask that the kernel holds for the inotify watch of this process
// on the given directory. The watch is found in /proc/self/fdinfo by the inode of the directory.
func kernelWatchMask(dir string) (uint32, bool, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, false, err
	}

	ino := "ino:" + strconv.FormatUint(uint64(info.Sys().(*syscall.Stat_t).Ino), 16)

	fds, err := ioutil.ReadDir("/proc/self/fdinfo")
	if err != nil {
		return 0, false, err
	}

	for _, fd := range fds {
		data, err := ioutil.ReadFile(filepath.Join("/proc/self/fdinfo", fd.Name()))
		if err != nil {
			// the descriptor can be closed between ReadDir and ReadFile
			continue
		}

		// inotify wd:1 ino:a0001 sdev:800013 mask:fff ignored_mask:0 ...
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 5 || fields[0] != "inotify" || fields[2] != ino {
				continue
			}

			mask, err := strconv.ParseUint(strings.TrimPrefix(fields[4], "mask:"), 16, 32)
			if err != nil {
				return 0, false, err
			}

			return uint32(mask), true, nil
		}
	}

	return 0, false, nil
}

// waitKernelWatchMask waits until this process has an inotify watch on the given directory
// and returns the mask that the kernel holds for it.
func waitKernelWatchMask(t *testing.T, dir string) uint32 {
	deadline := time.Now().Add(5 * time.Second)

	for {
		mask, found, err := kernelWatchMask(dir)
		if err != nil {
			t.Fatal(err)
		}

		if found {
			return mask
		}

		if time.Now().After(deadline) {
			t.Fatalf("No inotify watch on %s in /proc/self/fdinfo", dir)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// hasKernelWatch reports if this process has an inotify watch on the given directory.
func hasKernelWatch(t *testing.T, dir string) bool {
	_, found, err := kernelWatchMask(dir)
	if err != nil {
		t.Fatal(err)
	}

	return found
}

// waitNoKernelWatch waits until this process has no inotify watch on the given directory.
func waitNoKernelWatch(t *testing.T, dir string) {
	waitFor(t, "an inotify watch is still on "+dir, func() bool {
		return !hasKernelWatch(t, dir)
	})
}

// Issue #13: DirWatcher must register in the kernel only the events from fileMask and the events
// it needs for itself (IN_CREATE, IN_MOVE, IN_DELETE_SELF), instead of IN_ALL_EVENTS.
func TestDirWatcherKernelMask(t *testing.T) {
	skipWithoutFdinfo(t)

	// bits of the kernel mask that depend on the mask passed to inotify_add_watch
	const maskBits = IN_ALL_EVENTS | IN_ONESHOT | IN_EXCL_UNLINK
	const expected = IN_CLOSE_WRITE | IN_CREATE | IN_MOVE | IN_DELETE_SELF

	tests := []struct {
		name     string
		fileMask uint32
	}{
		{"EventsOnly", IN_CLOSE_WRITE},
		{"FlagsAreNotPassedToKernel", IN_CLOSE_WRITE | IN_ONESHOT | IN_EXCL_UNLINK},
	}

	for _, test := range tests {
		fileMask := test.fileMask

		t.Run(test.name, func(t *testing.T) {
			dir, err := ioutil.TempDir("", "TestDirWatcherKernelMask")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			dw, err := NewDirWatcher(ctx, fileMask, dir)
			if err != nil {
				t.Fatal(err)
			}

			mask := waitKernelWatchMask(t, dir)
			if mask&maskBits != expected {
				t.Errorf("Kernel mask of the root folder is %#x, but expected %#x", mask&maskBits, expected)
			}

			// the watch for a folder created later is added in another place
			subdir := filepath.Join(dir, "subfolder")
			err = os.Mkdir(subdir, os.ModePerm)
			if err != nil {
				t.Fatal(err)
			}

			mask = waitKernelWatchMask(t, subdir)
			if mask&maskBits != expected {
				t.Errorf("Kernel mask of the subfolder is %#x, but expected %#x", mask&maskBits, expected)
			}

			cancel()

			select {
			case <-dw.Done():
			case <-time.After(5 * time.Second):
				t.Error("DirWatcher did not close")
			}
		})
	}
}

// Issue #14: DirWatcher must keep delivering events after a watched subfolder is removed.
// The removal produces IN_DELETE_SELF and IN_IGNORED, and both ask Inotify to remove the same
// watch descriptor.
func TestDirWatcherRemovedSubfolder(t *testing.T) {
	skipWithoutFdinfo(t)

	dir, err := ioutil.TempDir("", "TestDirWatcherRemovedSubfolder")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CLOSE_WRITE, dir)
	if err != nil {
		t.Fatal(err)
	}

	subdir := filepath.Join(dir, "subfolder")
	probe := filepath.Join(dir, "probe")

	// the order in which the two removal requests arrive is not fixed, so repeat the cycle
	for cycle := 1; cycle <= 20; cycle++ {
		err = os.Mkdir(subdir, os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}

		// wait until DirWatcher watches the new subfolder
		waitKernelWatchMask(t, subdir)

		err = os.Remove(subdir)
		if err != nil {
			t.Fatal(err)
		}

		err = ioutil.WriteFile(probe, []byte("x"), 0644)
		if err != nil {
			t.Fatal(err)
		}

		select {
		case e := <-dw.C:
			if e.Path != probe {
				t.Fatalf("Wrong event received: %v", e)
			}
		case <-time.After(3 * time.Second):
			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Fatalf("No event for a write in the root folder after %d create+remove cycles", cycle)
		}
	}

	cancel()

	select {
	case <-dw.Done():
	case <-time.After(5 * time.Second):
		t.Error("DirWatcher did not close")
	}
}

// expectEvent fails the test when the next event of the watcher is not the expected one.
// The watch descriptor is not compared.
func expectEvent(t *testing.T, c <-chan FileEvent, mask uint32, path string) {
	select {
	case e := <-c:
		expected := InotifyEvent{EntryName: filepath.Base(path), Path: path, Mask: mask}
		e.Wd = 0
		if e.InotifyEvent != expected {
			t.Errorf("Expected %v, but got %v", expected, e.InotifyEvent)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("No %s event for %s", InMaskToString(mask), path)
	}
}

// NewDirWatcher must return an error when it cannot watch the root folder, and it must not
// leave an inotify instance behind.
func TestNewDirWatcherError(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestNewDirWatcherError")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	file := filepath.Join(dir, "file")
	err = ioutil.WriteFile(file, []byte("x"), 0644)
	if err != nil {
		t.Fatal(err)
	}

	closed := filepath.Join(dir, "closed")
	err = os.Mkdir(closed, 0)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		root string
		// isExpected reports if the error is the expected one
		isExpected       func(err error) bool
		skipForSuperuser bool
	}{
		{name: "MissingRoot", root: filepath.Join(dir, "missing"), isExpected: os.IsNotExist},
		{name: "RootIsFile", root: file, isExpected: func(err error) bool {
			return strings.Contains(err.Error(), syscall.ENOTDIR.Error())
		}},
		{name: "UnreadableRoot", root: closed, isExpected: os.IsPermission, skipForSuperuser: true},
	}

	waitNoInotifyFds(t)

	for _, test := range tests {
		test := test

		t.Run(test.name, func(t *testing.T) {
			if test.skipForSuperuser && os.Getuid() == 0 {
				t.Skip("The superuser can read each folder")
			}

			// the context is not cancelled: NewDirWatcher itself must close the instance
			dw, err := NewDirWatcher(context.Background(), IN_CREATE, test.root)
			if err == nil {
				t.Fatalf("Expected an error, but got DirWatcher %v", dw)
			}

			if !test.isExpected(err) {
				t.Errorf("Unexpected error: %v", err)
			}

			if fds := countInotifyFds(t); fds != 0 {
				t.Errorf("Expected no inotify descriptor after the error, but got %d", fds)
			}
		})
	}
}

// DirWatcher skips a subfolder that the process cannot read, and it watches the other ones.
func TestDirWatcherUnreadableSubfolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("The superuser can read each folder")
	}

	dir, err := ioutil.TempDir("", "TestDirWatcherUnreadableSubfolder")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	// "a-closed" is before "b-open" in the listing of the root folder
	err = os.Mkdir(filepath.Join(dir, "a-closed"), 0)
	if err != nil {
		t.Fatal(err)
	}

	open := filepath.Join(dir, "b-open")
	err = os.Mkdir(open, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CLOSE_WRITE, dir)
	if err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(open, "f")
	err = ioutil.WriteFile(file, []byte("x"), 0644)
	if err != nil {
		t.Fatal(err)
	}

	expectEvent(t, dw.C, IN_CLOSE_WRITE, file)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// The process can list a subfolder with the read permission only, but it cannot search it.
// DirWatcher sends IN_CREATE for the files of this subfolder, and it skips the folders below.
func TestDirWatcherSubfolderWithoutSearchPermission(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("The superuser can search each folder")
	}

	dir := t.TempDir()

	listed := filepath.Join(dir, "listed")
	err := os.MkdirAll(filepath.Join(listed, "sub"), os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	// "f" is before "sub" in the listing of the subfolder
	file := filepath.Join(listed, "f")
	writeFile(t, file)
	writeFile(t, filepath.Join(listed, "sub", "skipped"))

	err = os.Chmod(listed, 0444)
	if err != nil {
		t.Fatal(err)
	}
	// the removal of the temporary folder needs the search permission
	defer os.Chmod(listed, os.ModePerm)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
	if err != nil {
		t.Fatal(err)
	}

	expectEvent(t, dw.C, IN_CREATE, file)

	// The event of a new file is the next one: so there is no event for the file in "sub"
	last := filepath.Join(dir, "last")
	writeFile(t, last)
	expectEvent(t, dw.C, IN_CREATE, last)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// DirWatcher follows a root that is a symbolic link to a folder. It does not follow a
// symbolic link inside the tree: the link is a file.
func TestDirWatcherSymbolicLinks(t *testing.T) {
	skipWithoutFdinfo(t)

	dir, err := ioutil.TempDir("", "TestDirWatcherSymbolicLinks")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	// root -> real, real/link -> other
	real := filepath.Join(dir, "real")
	other := filepath.Join(dir, "other")
	root := filepath.Join(dir, "root")

	for _, folder := range []string{real, other} {
		err = os.Mkdir(folder, os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}
	}

	err = os.Symlink(real, root)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(other, filepath.Join(real, "link"))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, root)
	if err != nil {
		t.Fatal(err)
	}

	// the link inside the tree is a file that exists at start
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(root, "link"))

	if hasKernelWatch(t, other) {
		t.Error("Expected no watch on the target of the link inside the tree")
	}

	err = ioutil.WriteFile(filepath.Join(real, "f"), []byte("x"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(root, "f"))

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// At start DirWatcher sends IN_CREATE for each file that exists in the tree, and it watches
// each folder of the tree.
func TestDirWatcherExistingTree(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestDirWatcherExistingTree")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	nested := filepath.Join(dir, "a", "b")
	err = os.MkdirAll(nested, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	// in the order in which DirWatcher lists the tree
	existing := []string{
		filepath.Join(dir, "a", "b", "f1"),
		filepath.Join(dir, "a", "f2"),
		filepath.Join(dir, "f3"),
	}

	for _, file := range existing {
		err = ioutil.WriteFile(file, []byte("x"), 0644)
		if err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range existing {
		expectEvent(t, dw.C, IN_CREATE, file)
	}

	created := filepath.Join(nested, "new")
	err = ioutil.WriteFile(created, []byte("x"), 0644)
	if err != nil {
		t.Fatal(err)
	}
	expectEvent(t, dw.C, IN_CREATE, created)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// DirWatcher must watch each folder of a new subtree, not only its top folder. "mkdir -p"
// creates the nested folders before DirWatcher reads the event for the first one.
func TestDirWatcherNestedNewFolders(t *testing.T) {
	skipWithoutFdinfo(t)

	dir, err := ioutil.TempDir("", "TestDirWatcherNestedNewFolders")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CLOSE_WRITE, dir)
	if err != nil {
		t.Fatal(err)
	}

	nested := filepath.Join(dir, "a", "b", "c")
	err = os.MkdirAll(nested, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	for _, folder := range []string{filepath.Join(dir, "a"), filepath.Join(dir, "a", "b"), nested} {
		waitKernelWatchMask(t, folder)
	}

	file := filepath.Join(nested, "f")
	writeFile(t, file)
	expectEvent(t, dw.C, IN_CLOSE_WRITE, file)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// DirWatcher must watch a folder that is moved into the tree, with its subfolders, and it
// sends IN_CREATE for the files that are in it.
func TestDirWatcherFolderMovedIn(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestDirWatcherFolderMovedIn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	root := filepath.Join(dir, "root")
	err = os.Mkdir(root, os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(filepath.Join(dir, "outside", "sub"), os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(dir, "outside", "sub", "existing"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, root)
	if err != nil {
		t.Fatal(err)
	}

	// the two folders are on one file system, so the rename is a move
	moved := filepath.Join(root, "moved")
	err = os.Rename(filepath.Join(dir, "outside"), moved)
	if err != nil {
		t.Fatal(err)
	}
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(moved, "sub", "existing"))

	// the watch of a folder is added before DirWatcher lists it, so "sub" has a watch now
	created := filepath.Join(moved, "sub", "new")
	writeFile(t, created)
	expectEvent(t, dw.C, IN_CREATE, created)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// After a watched folder is renamed, the events for its files must have the new path.
func TestDirWatcherFolderRenamed(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestDirWatcherFolderRenamed")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	err = os.MkdirAll(filepath.Join(dir, "old", "sub"), os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(dir, "old", "sub", "existing"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
	if err != nil {
		t.Fatal(err)
	}
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(dir, "old", "sub", "existing"))

	renamed := filepath.Join(dir, "new")
	err = os.Rename(filepath.Join(dir, "old"), renamed)
	if err != nil {
		t.Fatal(err)
	}

	// DirWatcher lists the renamed folder again. After this event it knows the new paths
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(renamed, "sub", "existing"))

	for _, file := range []string{filepath.Join(renamed, "f1"), filepath.Join(renamed, "sub", "f2")} {
		writeFile(t, file)
		expectEvent(t, dw.C, IN_CREATE, file)
	}

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// When a watched folder is moved out of the tree, DirWatcher must remove the watches of the
// folder and of its subfolders. If not, it sends events for files outside of the tree, with
// the paths that the files had before the move.
func TestDirWatcherFolderMovedOut(t *testing.T) {
	skipWithoutFdinfo(t)

	// the two folders are on one file system, so the rename is a move
	dir, err := ioutil.TempDir("", "TestDirWatcherFolderMovedOut")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	root := filepath.Join(dir, "root")
	err = os.MkdirAll(filepath.Join(root, "a", "sub"), os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, root)
	if err != nil {
		t.Fatal(err)
	}

	moved := filepath.Join(dir, "moved")
	err = os.Rename(filepath.Join(root, "a"), moved)
	if err != nil {
		t.Fatal(err)
	}

	waitNoKernelWatch(t, moved)
	waitNoKernelWatch(t, filepath.Join(moved, "sub"))

	// the files in the moved folder are outside of the tree: no event for them
	for _, file := range []string{filepath.Join(moved, "f1"), filepath.Join(moved, "sub", "f2")} {
		writeFile(t, file)
	}

	probe := filepath.Join(root, "probe")
	writeFile(t, probe)
	expectEvent(t, dw.C, IN_CREATE, probe)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// A folder can be moved over an empty watched folder. DirWatcher must watch the folder with
// its new path, and it must remove that watch when the folder leaves the tree.
func TestDirWatcherFolderMovedOverFolder(t *testing.T) {
	skipWithoutFdinfo(t)

	dir, err := ioutil.TempDir("", "TestDirWatcherFolderMovedOverFolder")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	root := filepath.Join(dir, "root")
	for _, folder := range []string{filepath.Join(root, "a"), filepath.Join(root, "b")} {
		err = os.MkdirAll(folder, os.ModePerm)
		if err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, "a", "existing"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, root)
	if err != nil {
		t.Fatal(err)
	}
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(root, "a", "existing"))

	// os.Rename does not replace a folder. The system call replaces an empty one
	err = syscall.Rename(filepath.Join(root, "a"), filepath.Join(root, "b"))
	if err != nil {
		t.Fatal(err)
	}

	// DirWatcher lists the folder after it added the watch with the new path
	expectEvent(t, dw.C, IN_CREATE, filepath.Join(root, "b", "existing"))

	outside := filepath.Join(dir, "outside")
	err = os.Rename(filepath.Join(root, "b"), outside)
	if err != nil {
		t.Fatal(err)
	}
	waitNoKernelWatch(t, outside)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

// A folder is moved into a new folder before DirWatcher watches the new folder. The kernel
// then sends no IN_MOVED_TO, and DirWatcher finds the moved folder when it lists the new
// one. The IN_MOVED_FROM event, which DirWatcher processes after that, must not remove the
// watches of the moved folder.
func TestDirWatcherFolderMovedToNewFolder(t *testing.T) {
	dir, err := ioutil.TempDir("", "TestDirWatcherFolderMovedToNewFolder")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)

	err = os.MkdirAll(filepath.Join(dir, "p", "a", "sub"), os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(filepath.Join(dir, "q"), os.ModePerm)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Rename(filepath.Join(dir, "p", "a"), filepath.Join(dir, "q", "a"))
	if err != nil {
		t.Fatal(err)
	}

	// the event for this file arrives after DirWatcher processed the events above
	probe := filepath.Join(dir, "probe")
	writeFile(t, probe)
	expectEvent(t, dw.C, IN_CREATE, probe)

	file := filepath.Join(dir, "q", "a", "sub", "f")
	writeFile(t, file)
	expectEvent(t, dw.C, IN_CREATE, file)

	cancel()
	waitDone(t, "DirWatcher", dw.Done())
}

func TestDirWatcher(t *testing.T) {
	ctx := context.Background()

	dir, err := ioutil.TempDir("", "TestDirWatcher")
	if err != nil {
		t.Error(err)
	}
	defer os.RemoveAll(dir)
	defer os.Remove(dir)

	t.Run("ExistingFile", func(t *testing.T) {

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		f, err := os.OpenFile(filepath.Join(dir, "f1"), os.O_CREATE, os.ModePerm)
		f.Close()

		defer os.Remove(filepath.Join(dir, "f1"))

		dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
		if err != nil {
			t.Error(err)
			t.Fail()
		}

		e := <-dw.C

		if e.EntryName != "f1" {
			t.Error("Expected EntryName f1 but got", e.EntryName)
		}

		if e.Path != filepath.Join(dir, "f1") {
			t.Error("Expected Path", filepath.Join(dir, "f1"), "but got", e.Path)
		}

		cancel()

		select {
		case <-dw.Done():
		case <-time.After(5 * time.Second):
			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("DirWatcher did not close")
		}

	})

	t.Run("FileInSubdir", func(t *testing.T) {

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
		if err != nil {
			t.Error(err)
		}

		err = os.Mkdir(filepath.Join(dir, "subfolder"), os.ModePerm)
		if err != nil {
			t.Error(err)
		}

		f, err := os.OpenFile(filepath.Join(dir, "subfolder", "f1"), os.O_CREATE, os.ModePerm)
		f.Close()

		e := <-dw.C

		if e.Eof {
			t.Errorf("EOF event received: %v", e)
		}

		if e.EntryName != "f1" {
			t.Errorf("Wrong event received: %v", e)
		}

		if e.Path != filepath.Join(dir, "subfolder", "f1") {
			t.Errorf("Wrong event received: %v", e)
		}

		// the kernel and the walk of the new subfolder can both report f1
		select {
		case second := <-dw.C:
			if !second.Eof && second.Path != e.Path {
				t.Errorf("Unexpected event received: %v", second)
			}
		default:
		}

		cancel()

		select {
		case <-dw.Done():
		case <-time.After(5 * time.Second):

			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("DirWatcher did not close")
		}

	})

	t.Run("ClosedDirwatcherWithNotConsumedEvents", func(t *testing.T) {

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
		if err != nil {
			t.Error(err)
		}

		err = os.Mkdir(filepath.Join(dir, "subfolder2"), os.ModePerm)
		if err != nil {
			t.Error(err)
		}

		f, err := os.OpenFile(filepath.Join(dir, "subfolder2", "f1"), os.O_CREATE, os.ModePerm)
		f.Close()

		cancel() // close the DirWatcher, but do not consume the events
		// the DirWatcher should close and the events should be discarded,
		// so that dw.Done() should be closed very soon

		select {
		case <-dw.Done():
		case <-time.After(5 * time.Second):

			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("DirWatcher did not close")
		}

	})

	t.Run("ClosedDirwatcherBecomesDone", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		dw, err := NewDirWatcher(ctx, IN_CREATE, dir)
		if err != nil {
			t.Error(err)
		}

		var wg sync.WaitGroup
		defer wg.Wait()

		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range dw.C {
				t.Logf("Event received: %v", e)
			}
		}()

		cancel()

		select {
		case <-dw.Done():
		case <-time.After(5 * time.Second):

			// output traces of all goroutines of the current program
			buf := make([]byte, 1<<16)
			n := runtime.Stack(buf, true)
			t.Logf("=== BEGIN goroutine stack dump ===\n%s\n=== END goroutine stack dump ===\n", buf[:n])

			t.Error("DirWatcher did not close")
		}
	})

	t.Run("QueueOverflow", func(t *testing.T) {
		root, err := ioutil.TempDir("", "TestDirWatcherQueueOverflow")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(root)

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// IN_Q_OVERFLOW is not in fileMask: DirWatcher delivers it for each fileMask
		dw, err := NewDirWatcher(ctx, IN_OPEN|IN_CLOSE_NOWRITE, root)
		if err != nil {
			t.Fatal(err)
		}

		file := filepath.Join(root, "overflow")
		err = ioutil.WriteFile(file, []byte("x"), 0644)
		if err != nil {
			t.Fatal(err)
		}

		overflowQueue(t, file)
		waitOverflow(t, dw.C)

		cancel()
		waitDone(t, "DirWatcher", dw.Done())
	})

	t.Run("DoneAfterCancelWhenRootIsRemoved", func(t *testing.T) {
		root, err := ioutil.TempDir("", "TestDirWatcherRootRemoved")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(root)

		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		dw, err := NewDirWatcher(ctx, IN_CREATE, root)
		if err != nil {
			t.Fatal(err)
		}

		// the kernel removes the only watch together with the folder
		err = os.Remove(root)
		if err != nil {
			t.Fatal(err)
		}

		// let the reader goroutine block in the read of the descriptor
		time.Sleep(50 * time.Millisecond)

		cancel()
		waitDone(t, "DirWatcher", dw.Done())
	})
}
