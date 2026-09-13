//go:build windows

package main

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// folderChanges is one folder's Windows change notification: a wait returns
// once a file in it was created, renamed, removed or written since the last
// wait. The connector reads ComfyUI's listening report again on each change
// (waitListening) instead of on a timer.
type folderChanges struct {
	handle windows.Handle
}

func watchFolder(folder string) (*folderChanges, error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	return watchExistingFolder(folder)
}

// watchExistingFolder watches a folder another program owns, without
// creating it.
func watchExistingFolder(folder string) (*folderChanges, error) {
	handle, err := windows.FindFirstChangeNotification(folder, false,
		windows.FILE_NOTIFY_CHANGE_FILE_NAME|windows.FILE_NOTIFY_CHANGE_LAST_WRITE)
	if err != nil {
		return nil, err
	}
	return &folderChanges{handle: handle}, nil
}

// wait waits for the folder's next change, done closing or ctx ending.
func (f *folderChanges) wait(ctx context.Context, done <-chan struct{}) error {
	_, err := waitAny(ctx, done, []*folderChanges{f}, nil)
	return err
}

func (f *folderChanges) close() { _ = windows.FindCloseChangeNotification(f.handle) }

var errFolderWaitDone = errors.New("the wait for the folder ended")

// waitAny waits for the first change of one of folders, the exit of one of
// processes (SYNCHRONIZE handles), done closing or ctx ending. It answers
// the index of the folder or process in that order, and rearms a changed
// folder. done answers errFolderWaitDone and ctx its error.
func waitAny(ctx context.Context, done <-chan struct{}, folders []*folderChanges, processes []windows.Handle) (int, error) {
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(stop)
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		case <-ended:
			return
		}
		_ = windows.SetEvent(stop)
	}()
	handles := make([]windows.Handle, 0, len(folders)+len(processes)+1)
	for _, f := range folders {
		handles = append(handles, f.handle)
	}
	handles = append(handles, processes...)
	handles = append(handles, stop)
	event, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
	if err != nil {
		return 0, err
	}
	index := int(event - windows.WAIT_OBJECT_0)
	if index < 0 || index >= len(handles)-1 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return 0, errFolderWaitDone
	}
	if index < len(folders) {
		if err := windows.FindNextChangeNotification(folders[index].handle); err != nil {
			return 0, err
		}
	}
	return index, nil
}

// openProcesses opens each live process of pids for SYNCHRONIZE; close
// releases the handles.
func openProcesses(pids []int) (handles []windows.Handle, close func()) {
	for _, pid := range pids {
		if h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)); err == nil {
			handles = append(handles, h)
		}
	}
	return handles, func() {
		for _, h := range handles {
			_ = windows.CloseHandle(h)
		}
	}
}

// openShared opens file for reading, sharing read, write and delete. A
// writer's atomic rename still holds the renamed file with delete access
// when its change wakes a reader, and a read that refused to share would
// miss that change.
func openShared(file string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: file, Err: err}
	}
	return os.NewFile(uintptr(handle), file), nil
}
