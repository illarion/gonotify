package gonotify

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// DirWatcher recursively watches the given root folder, waiting for file events.
// Events can be masked by providing fileMask. DirWatcher does not generate events for
// folders or subfolders.
type DirWatcher struct {
	C    chan FileEvent
	done chan struct{}
}

// readDirNames returns the sorted names of the entries of the folder dir
func readDirNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}

	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return nil, err
	}

	sort.Strings(names)

	return names, nil
}

// watchTree adds a watch for the folder dir and for each folder below it, and calls found for
// each file below it. A folder is listed after its watch is added: so for each file of the
// folder, found is called or the kernel sends an event, or both.
// An entry that the process cannot read, or that is removed in the meantime, is skipped.
// Each other error stops the walk
func watchTree(i *Inotify, mask uint32, dir string, found func(path string)) error {
	_, err := i.AddWatch(dir, mask)
	if err != nil {
		return err
	}

	names, err := readDirNames(dir)
	if err != nil {
		return err
	}

	for _, name := range names {
		path := filepath.Join(dir, name)

		info, err := os.Lstat(path)
		if err != nil {
			continue
		}

		if !info.IsDir() {
			found(path)
			continue
		}

		err = watchTree(i, mask, path, found)
		if err != nil && !os.IsPermission(err) && !os.IsNotExist(err) {
			return err
		}
	}

	return nil
}

// createEvent returns the IN_CREATE event that DirWatcher generates for a file that it found
// in a folder
func createEvent(path string) FileEvent {
	return FileEvent{
		InotifyEvent: InotifyEvent{
			EntryName: filepath.Base(path),
			Path:      path,
			Mask:      IN_CREATE,
		},
	}
}

// NewDirWatcher creates DirWatcher recursively waiting for events in the given root folder and
// emitting FileEvents in channel C, that correspond to fileMask. Folder events are ignored (having IN_ISDIR set to 1).
// It returns an error when it cannot watch or list the root folder. A subfolder that it cannot
// read is skipped. Each other error for a subfolder is returned, for example when the limit of
// watches is reached.
// A root that is a symbolic link to a folder is followed, and the paths of the events go
// through the link. A symbolic link inside the tree is not followed: it is a file
func NewDirWatcher(ctx context.Context, fileMask uint32, root string) (*DirWatcher, error) {
	dw := &DirWatcher{
		C:    make(chan FileEvent),
		done: make(chan struct{}),
	}

	// cancel closes the Inotify instance when NewDirWatcher returns an error
	ctx, cancel := context.WithCancel(ctx)

	i, err := NewInotify(ctx)
	if err != nil {
		cancel()
		return nil, err
	}

	queue := make([]FileEvent, 0, 100)

	// Ask the kernel only for the events from fileMask and for the events DirWatcher needs for
	// itself: IN_CREATE to find new subfolders and IN_DELETE_SELF to drop the removed ones.
	// Bits of fileMask that are not events (like IN_ONESHOT) are not passed to the kernel.
	watchMask := fileMask&IN_ALL_EVENTS | IN_CREATE | IN_DELETE_SELF

	err = watchTree(i, watchMask, root, func(path string) {
		//fake event for existing files
		queue = append(queue, createEvent(path))
	})

	if err != nil {
		cancel()
		<-i.Done()
		return nil, err
	}

	events := make(chan FileEvent)

	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()

		for _, event := range queue {
			select {
			case <-ctx.Done():
				close(events)
				return
			case events <- event:

			}
		}
		queue = nil

		for {

			select {
			case <-ctx.Done():
				close(events)
				return
			default:
			}

			raw, err := i.Read()
			if err != nil {
				close(events)
				return
			}

			select {
			case <-ctx.Done():
				close(events)
				return
			default:
			}

			for _, event := range raw {

				// Skip ignored events queued from removed watchers
				if event.Mask&IN_IGNORED == IN_IGNORED {
					continue
				}

				// Add watch for folders created in watched folders (recursion)
				if event.Mask&(IN_CREATE|IN_ISDIR) == IN_CREATE|IN_ISDIR {

					// After the watch for subfolder is added, it may be already late to detect files
					// created there right after subfolder creation, so we should generate such events
					// ourselves:
					filepath.Walk(event.Path, func(path string, f os.FileInfo, err error) error {
						if err != nil {
							return nil
						}

						if !f.IsDir() {
							// fake event, but there can be duplicates of this event provided by real watcher
							select {
							case <-ctx.Done():
								return nil
							case events <- createEvent(path): //noop
							}
						}

						return nil
					})

					// Wait for further files to be added
					i.AddWatch(event.Path, watchMask)

					continue
				}

				// Remove watch for deleted folders
				if event.Mask&IN_DELETE_SELF == IN_DELETE_SELF {
					i.RmWd(event.Wd)
					continue
				}

				// Skip sub-folder events
				if event.Mask&IN_ISDIR == IN_ISDIR {
					continue
				}

				select {
				case <-ctx.Done():
					return
				case events <- FileEvent{
					InotifyEvent: event,
				}: //noop
				}
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(dw.C)

		for {
			select {
			case <-ctx.Done():
				// drain events
				for {
					select {
					case _, ok := <-events:
						if !ok {
							return
						}
					default:
						return
					}
				}
			case event, ok := <-events:
				if !ok {
					select {
					case <-ctx.Done():
					case dw.C <- FileEvent{
						Eof: true,
					}:
					}
					return
				}

				// Skip events not conforming with provided mask. IN_Q_OVERFLOW always passes:
				// it tells that events are lost
				if event.Mask&(fileMask|IN_Q_OVERFLOW) == 0 {
					continue
				}

				select {
				case dw.C <- event:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	go func() {
		wg.Wait()
		<-i.Done()
		// The context is done here. This call only releases the derived context on each path
		cancel()
		close(dw.done)
	}()

	return dw, nil
}

// Done returns a channel that is closed when DirWatcher is done
func (dw *DirWatcher) Done() <-chan struct{} {
	return dw.done
}
