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

	// cancel closes the Inotify instance when NewDirWatcher returns an error, and after an
	// error of Read
	ctx, cancel := context.WithCancel(ctx)

	i, err := NewInotify(ctx)
	if err != nil {
		cancel()
		return nil, err
	}

	queue := make([]FileEvent, 0, 100)

	// Ask the kernel only for the events from fileMask and for the events DirWatcher needs for
	// itself: IN_CREATE and IN_MOVED_TO to find new subfolders, IN_MOVED_FROM and
	// IN_DELETE_SELF to drop the ones that are moved away or removed.
	// Bits of fileMask that are not events (like IN_ONESHOT) are not passed to the kernel.
	watchMask := fileMask&IN_ALL_EVENTS | IN_CREATE | IN_MOVE | IN_DELETE_SELF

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

			// the error is checked after the events: Read can return the two together
			raw, err := i.Read()

			select {
			case <-ctx.Done():
				close(events)
				return
			default:
			}

			for _, event := range raw {

				// Skip ignored events queued from removed watchers
				if event.Is(IN_IGNORED) {
					continue
				}

				// A folder is moved out of a watched folder: remove the watches of its tree,
				// because their paths are not valid now. When the folder stays in the tree,
				// IN_MOVED_TO follows and the watches are added again with the new paths.
				if event.Is(IN_MOVED_FROM | IN_ISDIR) {
					i.rmWatch(event.Path, true)
					continue
				}

				// A folder is created in a watched folder, or moved into it: watch its tree and
				// send IN_CREATE for the files that are already in it.
				if event.Is(IN_ISDIR) && event.IsAny(IN_CREATE, IN_MOVED_TO) {
					// Each error is ignored. The folder can be removed again at any moment. At
					// the limit of watches the folder gets no watch
					watchTree(i, watchMask, event.Path, func(path string) {
						select {
						case <-ctx.Done():
						case events <- createEvent(path):
						}
					})

					continue
				}

				// Remove watch for deleted folders
				if event.Is(IN_DELETE_SELF) {
					i.RmWd(event.Wd)
					continue
				}

				// Skip sub-folder events
				if event.Is(IN_ISDIR) {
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

			if err != nil {
				close(events)
				return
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
					// Inotify delivers no more events after an error: release the instance
					cancel()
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
