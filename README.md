## Gonotify 

Simple Golang inotify wrapper.

[![GoDoc](https://godoc.org/github.com/illarion/gonotify/v4?status.svg)](https://godoc.org/github.com/illarion/gonotify/v4)

### Provides following primitives:

* Low level
  * `Inotify` - wrapper around [inotify(7)](http://man7.org/linux/man-pages/man7/inotify.7.html)
  * `InotifyEvent` - generated file/folder event. See [What an event contains](#what-an-event-contains).

* Higher level
  * `FileWatcher` - higher level utility, helps to watch the list of files for changes, creation or removal
  * `DirWatcher` - higher level utility, recursively watches given root folder for added, removed or changed files.
  * `FileEvent` - embeds `InotifyEvent` and keeps additional field `Eof` to notify user that there will be no more events.

Use `FileWatcher` and `DirWatcher` as an example and build your own utility classes.

### Usage

```go
package main

import (
  "fmt"
  "github.com/illarion/gonotify/v4"
  "time"
  "context"
)

func main() {

  ctx, cancel := context.WithCancel(context.Background())

  watcher, err := gonotify.NewDirWatcher(ctx, gonotify.IN_CREATE|gonotify.IN_CLOSE, "/tmp")
  if err != nil {
    panic(err)
  }

  main:
  for {
    select {
    case event := <-watcher.C:
      fmt.Printf("Event: %s\n", event)

      if event.Is(gonotify.IN_CREATE) {
        fmt.Printf("File created: %s\n", event.Path)
      }

      if event.IsAny(gonotify.IN_CLOSE, gonotify.IN_CLOSE_WRITE) {
        fmt.Printf("File closed: %s\n", event.Path)
      }

    case <-time.After(5 * time.Second):
      fmt.Println("Good bye!")
      cancel()
      break main
    }
  }
  
  // Wait for watcher to finish all internal goroutines
  <-watcher.Done()
  fmt.Println("Watcher is done")
  
}
```

### What an event contains

`InotifyEvent` has these fields:

| Field | Content |
|---|---|
| `Wd` | Watch descriptor, the value that `AddWatch` returned. |
| `Path` | Full path of the file or directory: the path of the watch joined with `EntryName`. |
| `EntryName` | Name of the file or directory inside the watched directory, as `event->name` in C. Empty when the event is for the watched file or directory itself. |
| `Mask` | Bits that describe the event. `IN_ISDIR` is set when the subject of the event is a directory. |
| `Cookie` | Usually 0. Linked events, like `IN_MOVED_FROM` and `IN_MOVED_TO`, have an equal cookie. |

Example: `Inotify` has one watch, on the directory `/data/watched`, with `IN_ALL_EVENTS`. The values come from a run on Linux 7.0.

| Operation | `EntryName` | `Path` | `Mask` |
|---|---|---|---|
| Create the file `/data/watched/f` | `f` | `/data/watched/f` | `IN_CREATE` |
| Create the subfolder `/data/watched/sub` | `sub` | `/data/watched/sub` | `IN_CREATE\|IN_ISDIR` |
| Remove the subfolder `/data/watched/sub` | `sub` | `/data/watched/sub` | `IN_DELETE\|IN_ISDIR` |
| `chmod` of `/data/watched` itself | empty | `/data/watched` | `IN_ATTRIB\|IN_ISDIR` |
| Remove `/data/watched` itself | empty | `/data/watched` | `IN_DELETE_SELF` |

Use `Path` to open or compare the file, and `EntryName` when you need only the name.

The three primitives do not deliver the same events:

* `Inotify` delivers each event that the kernel sends for the masks passed to `AddWatch`, directory events included. One event is not delivered: `Inotify` consumes `IN_IGNORED` and removes that watch from its list.
* `DirWatcher` delivers file events from the root folder and from all subfolders, for the events in `fileMask`. It drops the events that have `IN_ISDIR`, and it consumes `IN_DELETE_SELF`: it uses these events to add and remove its own watches. At start it sends an `IN_CREATE` event for each file that already exists. It does the same for the files in a new subfolder, and in a folder that is moved into the tree or renamed inside it. So such a file can produce more than one `IN_CREATE` event. These generated events carry no watch descriptor (`Wd` is 0), and `fileMask` applies to them too.
* `FileWatcher` watches the parent directory of each listed file with `mask`. It delivers only the events whose `Path` is equal to one of the listed paths.

All three primitives deliver `IN_Q_OVERFLOW`. The kernel sends this event when the queue of the inotify instance is full, which means that events are lost. The event belongs to no watch: `Wd` is -1, and `Path` and `EntryName` are empty. `DirWatcher` and `FileWatcher` deliver it for each mask. After this event, read the state of the files again. `DirWatcher` can have no watch on a subfolder that was created during the loss; create a new `DirWatcher` to watch it.

`DirWatcher` has these limits:

* When the kernel refuses the watch for a new folder, for example at the limit of `/proc/sys/fs/inotify/max_user_watches`, `DirWatcher` reports no error. It delivers no events from that folder.
* After a subfolder is renamed, an event for a file in that subfolder carries the old path when it occurs before `DirWatcher` has processed the rename.
* `DirWatcher` does not follow a rename of the root folder. The events keep the path that `NewDirWatcher` received.

### Migration from v3 to v4

Change the import path to `github.com/illarion/gonotify/v4`.

#### Breaking change: `InotifyEvent.Name` is removed

In v3, `InotifyEvent.Name` held the full path. In C, `event->name` holds only the file name, so the field name was confusing ([#12](https://github.com/illarion/gonotify/issues/12)). In v4 the full path is in `Path`, and the new field `EntryName` holds the name inside the watched directory. See [What an event contains](#what-an-event-contains).

Code that reads `event.Name` does not compile with v4:

```
event.Name undefined (type InotifyEvent has no field or method Name)
```

Replace `event.Name` with `event.Path` to keep the behavior of v3. The same applies to `FileEvent`, which embeds `InotifyEvent`.

`InotifyEvent.String()` and `InotifyEvent.GoString()` print `EntryName` and `Path` in place of `Name`.

#### Other changes

* `DirWatcher` registers in the kernel only the events from `fileMask`, plus `IN_CREATE`, `IN_MOVED_TO` and `IN_DELETE_SELF`, which it needs for itself. v3 registered `IN_ALL_EVENTS` and dropped the unwanted events in the process, which cost CPU on a busy directory. The smaller mask does not change the events on `DirWatcher.C` ([#13](https://github.com/illarion/gonotify/issues/13)).
* `DirWatcher` continues to deliver events after a watched subfolder is removed. In v3 it stopped ([#14](https://github.com/illarion/gonotify/issues/14)).
* `DirWatcher` watches each folder of a new subtree. v3 watched a nested folder only when its parent had a watch before the nested folder was created. So v3 sent no events for the files in the nested folders of a fast `mkdir -p a/b/c`, and none for the files in a folder that was moved into the tree.
* After a subfolder is renamed inside the tree, `DirWatcher` sends the events for its files with the new path. v3 sent them with the old path. `DirWatcher` also sends an `IN_CREATE` event with the new path for each file that is in the folder.
* `NewDirWatcher` returns an error when the root folder is missing, is not a folder, or is not readable. v3 returned a `DirWatcher` that had no watch. A subfolder that is not readable is skipped, as in v3. A root that is a symbolic link to a folder is watched through the link; v3 added no watch for it.
* `Inotify`, `DirWatcher` and `FileWatcher` deliver `IN_Q_OVERFLOW` when the kernel loses events. v3 dropped this event, so the loss was not visible.
* `Inotify.RmWd` and `Inotify.RmWatch` return an error for an unknown watch descriptor or path. In v3 they blocked until the context was cancelled ([#11](https://github.com/illarion/gonotify/pull/11)).

## License
MIT. See [LICENSE](LICENSE) file for more details.

