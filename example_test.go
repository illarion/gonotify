package gonotify_test

import (
	"context"
	"fmt"
	"io/ioutil"
	"os"
	"path/filepath"

	"github.com/illarion/gonotify/v4"
)

func ExampleNewDirWatcher() {
	dir, err := ioutil.TempDir("", "example")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithCancel(context.Background())

	watcher, err := gonotify.NewDirWatcher(ctx, gonotify.IN_CLOSE_WRITE, dir)
	if err != nil {
		panic(err)
	}

	err = ioutil.WriteFile(filepath.Join(dir, "report.txt"), []byte("data"), 0644)
	if err != nil {
		panic(err)
	}

	event := <-watcher.C
	if event.Is(gonotify.IN_CLOSE_WRITE) {
		fmt.Println("File closed:", event.EntryName)
	}

	cancel()

	// Wait for watcher to finish all internal goroutines
	<-watcher.Done()
	fmt.Println("Watcher is done")

	// Output:
	// File closed: report.txt
	// Watcher is done
}
