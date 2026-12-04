//go:build linux
// +build linux

package gonotify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/illarion/gonotify/v4/syscallf"
)

const (
	// maxEvents is the maximum number of events to read in one syscall
	maxEvents = 1024
	// readBufferSize is the size of the buffer for one read: maxEvents records with the longest name
	readBufferSize = maxEvents * (syscall.SizeofInotifyEvent + syscall.NAME_MAX + 1)
)

type addWatchResult struct {
	wd  int
	err error
}

type addWatchRequest struct {
	pathName string
	mask     uint32
	result   chan addWatchResult
}

type rmWdRequest struct {
	wd      int
	ignored bool // if true, the watch was removed automatically
	result  chan error
}

type rmPathRequest struct {
	pathName string
	tree     bool // if true, each watch below pathName is removed too
	result   chan error
}

type eventItem struct {
	InotifyEvent
	err error
}

// inotifyEventHeader is the fixed part of struct inotify_event from sys/inotify.h.
// syscall.InotifyEvent is not used for it: that type has a field for the name, which makes it
// 20 bytes long, while the kernel writes 16 bytes when the event has no name
type inotifyEventHeader struct {
	Wd     int32
	Mask   uint32
	Cookie uint32
	Len    uint32
}

// the build fails when inotifyEventHeader does not have the size of the kernel header
var _ = [1]struct{}{}[unsafe.Sizeof(inotifyEventHeader{})-syscall.SizeofInotifyEvent]

// bytes returns the memory of the header, to copy it from or to a buffer of the kernel
func (h *inotifyEventHeader) bytes() []byte {
	return (*[syscall.SizeofInotifyEvent]byte)(unsafe.Pointer(h))[:]
}

// parseEvent decodes the inotify_event record at the start of buf. It returns the header, the
// name and the size of the record in bytes. ok is false when buf does not hold a whole record
func parseEvent(buf []byte) (header inotifyEventHeader, name string, size int, ok bool) {
	if len(buf) < syscall.SizeofInotifyEvent {
		return header, "", 0, false
	}

	copy(header.bytes(), buf)

	// the comparison is in uint64: on a 32-bit platform int(header.Len) can be negative
	if uint64(header.Len) > uint64(len(buf)-syscall.SizeofInotifyEvent) {
		return header, "", 0, false
	}

	size = syscall.SizeofInotifyEvent + int(header.Len)
	name = strings.TrimRight(string(buf[syscall.SizeofInotifyEvent:size]), "\x00")

	return header, name, size, true
}

// readFile reads the inotify descriptor. It is a variable so that a test can make the read fail.
// Only an init function can set it: the reader goroutines read it without a lock
var readFile = (*os.File).Read

// Inotify is the low level wrapper around inotify_init(), inotify_add_watch() and inotify_rm_watch()
type Inotify struct {
	ctx        context.Context
	done       chan struct{}
	addWatchIn chan addWatchRequest
	rmByWdIn   chan rmWdRequest
	rmByPathIn chan rmPathRequest
	eventsOut  chan eventItem

	readMutex sync.Mutex
}

// NewInotify creates new inotify instance
func NewInotify(ctx context.Context) (*Inotify, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}

	file := os.NewFile(uintptr(fd), "inotify")

	inotify := &Inotify{
		ctx:        ctx,
		done:       make(chan struct{}),
		addWatchIn: make(chan addWatchRequest),
		rmByWdIn:   make(chan rmWdRequest),
		rmByPathIn: make(chan rmPathRequest),
		eventsOut:  make(chan eventItem, maxEvents),
	}

	type getPathRequest struct {
		wd     int
		result chan string
	}

	getPathIn := make(chan getPathRequest)

	wg := sync.WaitGroup{}

	wg.Add(1)
	go func() {
		//defer cancel()
		<-ctx.Done()
		// Wake the reader goroutine: it waits in file.Read when the kernel has no event to send
		file.SetReadDeadline(time.Now())
		wg.Done()
	}()

	wg.Add(1)
	// read events goroutine. Only this goroutine reads the inotify file descriptor
	go func() {
		defer wg.Done()
		defer close(inotify.eventsOut)

		// reusable buffers for reading inotify events. Make sure they're not
		// leaked into other goroutines, as they're not thread safe
		buf := make([]byte, readBufferSize)

		for {

			select {
			case <-ctx.Done():
				return
			default:
			}

			var n int

			for {

				select {
				case <-ctx.Done():
					return
				default:
				}

				n, err = readFile(file, buf)
				if err != nil {

					// the read deadline interrupts the read when the context is done
					select {
					case <-ctx.Done():
						return
					default:
					}

					// if we got an error, we should return
					select {
					case inotify.eventsOut <- eventItem{
						InotifyEvent: InotifyEvent{},
						err:          err,
					}:
					default:
					}

					return
				}

				if n > 0 {
					break
				}
			}

			offset := 0
			for offset < n {
				event, name, size, ok := parseEvent(buf[offset:n])
				if !ok {
					// the kernel writes whole records only, so the rest of the buffer is not usable
					break
				}
				offset += size

				req := getPathRequest{wd: int(event.Wd), result: make(chan string)}
				var watchName string

				select {
				case <-ctx.Done():
					return
				case getPathIn <- req:

					select {
					case <-ctx.Done():
						return
					case watchName = <-req.result:
					}

				}

				// Events of a watch that is already removed are dropped. IN_Q_OVERFLOW is not:
				// it belongs to no watch (wd is -1, the path is empty) and tells that events are lost
				if watchName == "" && event.Mask&IN_Q_OVERFLOW == 0 {
					continue
				}

				inotifyEvent := InotifyEvent{
					Wd:        int(event.Wd),
					EntryName: name,
					Path:      filepath.Join(watchName, name),
					Mask:      event.Mask,
					Cookie:    event.Cookie,
				}

				// watch was removed explicitly or automatically
				if inotifyEvent.Is(IN_IGNORED) {

					// remove watch

					result := make(chan error)

					select {
					case <-ctx.Done():
						return
					case inotify.rmByWdIn <- rmWdRequest{
						wd:      int(event.Wd),
						ignored: true,
						result:  result,
					}:
					case <-time.After(1 * time.Second):
						// the request was not delivered, so there will be no reply
						continue
					}

					select {
					case <-ctx.Done():
						return
					case err := <-result:
						if err != nil {
							// TODO log error
						}
					}

					continue

				}

				select {
				case <-ctx.Done():
					return
				case inotify.eventsOut <- eventItem{
					InotifyEvent: inotifyEvent,
					err:          nil,
				}:
				}

			}

		}

	}()

	wg.Add(1)
	// main goroutine (handle channels)
	go func() {
		//defer cancel()
		defer wg.Done()

		watches := make(map[string]int)
		paths := make(map[int]string)

		for {
			select {
			case <-ctx.Done():

				// Handle pending requests
				draining := true

				for draining {
					select {
					case req := <-inotify.addWatchIn:
						// Send error to addWatch requests
						select {
						case req.result <- addWatchResult{
							wd:  0,
							err: errors.New("Inotify instance closed"),
						}:
						default:
						}
					case <-inotify.rmByWdIn:
					case <-inotify.addWatchIn:
					case <-inotify.rmByPathIn:
					case <-getPathIn:

					default:
						draining = false
					}
				}

				// The watches are not removed here one by one: the kernel removes all of them
				// when the descriptor is closed

				return
			case req := <-inotify.addWatchIn:
				wd, err := syscall.InotifyAddWatch(fd, req.pathName, req.mask)
				if err == nil {
					// The kernel returns the same wd for a file or a folder that already has
					// a watch, also after a rename. The wd then gets the new path, and the
					// old path does not belong to a watch
					if old, ok := paths[wd]; ok && watches[old] == wd {
						delete(watches, old)
					}
					watches[req.pathName] = wd
					paths[wd] = req.pathName
				}
				select {
				case req.result <- addWatchResult{wd: wd, err: err}:
				case <-ctx.Done():
				}
			case req := <-inotify.rmByWdIn:
				pathName, ok := paths[req.wd]
				if !ok {
					// The watch is already removed: IN_DELETE_SELF and IN_IGNORED both ask to remove
					// the same wd. Reply anyway, the sender waits for the result
					select {
					case req.result <- errors.New("watch descriptor not found"):
					case <-ctx.Done():
					}
					continue
				}

				var err error
				if !req.ignored {
					_, err = syscallf.InotifyRmWatch(fd, req.wd)
				}

				// After a folder is moved over a watched folder, the path belongs to the wd of
				// the folder that was moved
				if watches[pathName] == req.wd {
					delete(watches, pathName)
				}
				delete(paths, req.wd)

				select {
				case req.result <- err:
				case <-ctx.Done():
				}
			case req := <-inotify.rmByPathIn:
				if req.tree {
					// An error is not reported for these watches: the kernel removes the watch
					// of a folder itself when the folder is removed
					prefix := req.pathName + string(filepath.Separator)
					for pathName, wd := range watches {
						if !strings.HasPrefix(pathName, prefix) {
							continue
						}

						syscallf.InotifyRmWatch(fd, wd)

						delete(watches, pathName)
						delete(paths, wd)
					}
				}

				wd, ok := watches[req.pathName]
				if !ok {
					// Reply anyway, the sender waits for the result
					select {
					case req.result <- errors.New("watch path not found"):
					case <-ctx.Done():
					}
					continue
				}

				_, err := syscallf.InotifyRmWatch(fd, wd)

				delete(watches, req.pathName)
				delete(paths, wd)

				select {
				case req.result <- err:
				case <-ctx.Done():
				}
			case req := <-getPathIn:
				wd := paths[req.wd]
				select {
				case req.result <- wd:
				case <-ctx.Done():
				}
			}
		}
	}()

	go func() {
		//defer cancel()
		wg.Wait()
		// The reader and the main goroutine are finished, so nobody uses the descriptor now
		file.Close()
		close(inotify.done)
	}()

	return inotify, nil
}

// Done returns a channel that is closed when Inotify is done
func (i *Inotify) Done() <-chan struct{} {
	return i.done
}

// AddWatch adds given path to list of watched files / folders
func (i *Inotify) AddWatch(pathName string, mask uint32) (int, error) {

	req := addWatchRequest{
		pathName: pathName,
		mask:     mask,
		result:   make(chan addWatchResult),
	}

	select {
	case <-i.ctx.Done():
		return 0, i.ctx.Err()
	case i.addWatchIn <- req:

		select {
		case <-i.ctx.Done():
			return 0, i.ctx.Err()
		case result := <-req.result:
			return result.wd, result.err
		}
	}
}

// RmWd removes watch by watch descriptor
func (i *Inotify) RmWd(wd int) error {

	req := rmWdRequest{
		wd:      wd,
		ignored: false,
		result:  make(chan error),
	}

	select {
	case <-i.ctx.Done():
		return i.ctx.Err()
	case i.rmByWdIn <- req:
	}

	select {
	case <-i.ctx.Done():
		return i.ctx.Err()
	case err := <-req.result:
		return err
	}

}

// RmWatch removes watch by pathName
func (i *Inotify) RmWatch(pathName string) error {
	return i.rmWatch(pathName, false)
}

// rmWatch removes the watch by pathName. With tree, it also removes each watch below
// pathName
func (i *Inotify) rmWatch(pathName string, tree bool) error {

	req := rmPathRequest{
		pathName: pathName,
		tree:     tree,
		result:   make(chan error),
	}

	select {
	case <-i.ctx.Done():
		return i.ctx.Err()
	case i.rmByPathIn <- req:
	}

	select {
	case <-i.ctx.Done():
		return i.ctx.Err()
	case err := <-req.result:
		return err
	}
}

// Read reads portion of InotifyEvents and may fail with an error. If no events are available, it will
// wait forever, until context is cancelled. Read can return events together with an error:
// handle the events first. After an error of the inotify descriptor, Read returns the events
// that Inotify already holds, then an error on each call. Cancel the context to release the
// instance.
func (i *Inotify) Read() ([]InotifyEvent, error) {
	i.readMutex.Lock()
	defer i.readMutex.Unlock()

	events := make([]InotifyEvent, 0, maxEvents)

	select {
	case <-i.ctx.Done():
		return events, i.ctx.Err()
	case <-i.Done():
		return events, errors.New("inotify closed")
	case evt, ok := <-i.eventsOut:

		if !ok {
			return events, errors.New("inotify closed")
		}
		if evt.err != nil {
			return events, evt.err
		}

		if evt.InotifyEvent.Wd != 0 {
			// append first event
			events = append(events, evt.InotifyEvent)
		}

		if len(events) >= maxEvents {
			return events, nil
		}

		// read all available events
	read:
		for {

			select {
			case <-i.ctx.Done():
				return events, i.ctx.Err()
			case <-i.Done():
				return events, errors.New("inotify closed")
			case evt, ok := <-i.eventsOut:
				if !ok {
					return events, errors.New("inotify closed")
				}
				if evt.err != nil {
					return events, evt.err
				}

				if evt.InotifyEvent.Wd != 0 {
					// append event
					events = append(events, evt.InotifyEvent)
				}

				if len(events) >= maxEvents {
					return events, nil
				}

			default:
				break read
			}

		}

	}

	return events, nil
}

// ReadDeadline waits for InotifyEvents until deadline is reached, or context is cancelled. If
// deadline is reached, it will return all events read until that point. As Read, it can return
// events together with an error.
func (i *Inotify) ReadDeadline(deadline time.Time) ([]InotifyEvent, error) {
	i.readMutex.Lock()
	defer i.readMutex.Unlock()

	events := make([]InotifyEvent, 0, maxEvents)

	for {
		select {
		case <-i.ctx.Done():
			return events, i.ctx.Err()
		case <-i.Done():
			return events, errors.New("Inotify closed")
		case <-time.After(time.Until(deadline)):
			return events, nil
		case evt, ok := <-i.eventsOut:
			if !ok {
				return events, errors.New("Inotify closed")
			}
			if evt.err != nil {
				return events, evt.err
			}

			events = append(events, evt.InotifyEvent)

			if len(events) >= maxEvents {
				return events, nil
			}

		}
	}

}
