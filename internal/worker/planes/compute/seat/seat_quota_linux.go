//go:build linux

package seat

import (
	"errors"
	"io"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func walkScratch(root string, measure *scratchMeasure, staged func(id fileID) (int64, bool)) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if !errors.Is(err, unix.ENOENT) {
			measure.fail("the folder %s cannot be opened: %v", root, err)
		}
		return
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		unix.Close(fd)
		measure.note(err)
		return
	}
	walker := &scratchWalker{measure: measure, device: stat.Dev, staged: staged}
	walker.directory(fd, &stat, nil)
}

type scratchWalker struct {
	measure *scratchMeasure
	device  uint64
	staged  func(id fileID) (int64, bool)
}

func (w *scratchWalker) otherDevice(name string) {
	w.measure.fail("the entry %q of the seat's folders is on another device (a subvolume or a mount)", name)
}

func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

func denied(err error) bool { return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) }

func (w *scratchWalker) directory(pathFD int, stat *unix.Stat_t, path []string) {
	m := w.measure
	m.charge(stat.Blocks*512, false, fileID{})
	if len(path) > scratchQuotaMaxDepth {
		unix.Close(pathFD)
		m.fail("the seat's folders are deeper than %d levels", scratchQuotaMaxDepth)
		return
	}
	if mode := stat.Mode & 0o7777; mode&0o700 != 0o700 {

		if err := unix.Chmod("/proc/self/fd/"+strconv.Itoa(pathFD), mode|0o700); err != nil {
			unix.Close(pathFD)
			m.fail("the Worker cannot open a folder of the seat (mode %o): %v", mode, err)
			return
		}
	}
	dirFD, err := unix.Openat(pathFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	unix.Close(pathFD)
	if err != nil {
		switch {
		case gone(err):
		case denied(err):
			m.fail("the Worker cannot open a folder of the seat: %v", err)
		default:
			m.note(err)
		}
		return
	}
	file := os.NewFile(uintptr(dirFD), "scratch")
	defer file.Close()
	for !m.over() {
		batch, err := file.ReadDir(scratchQuotaReadBatch)
		for _, entry := range batch {
			if m.over() {
				return
			}
			w.entry(dirFD, entry.Name(), path)
		}
		if errors.Is(err, io.EOF) || (err == nil && len(batch) == 0) {
			return
		}
		if err != nil {
			m.note(err)
			return
		}
	}
}

func (w *scratchWalker) entry(dirFD int, name string, path []string) {
	m := w.measure
	var stat unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if !gone(err) {
			m.note(err)
		}
		return
	}
	if stat.Dev != w.device {
		w.otherDevice(name)
		return
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		id := fileID{device: stat.Dev, inode: stat.Ino}
		if w.staged != nil && stat.Mode&unix.S_IFMT == unix.S_IFREG {
			if size, ok := w.staged(id); ok && stat.Size <= size {

				m.charge(max(stat.Blocks*512-stagedAllowance(size), 0), stat.Nlink > 1, id)
				return
			}
		}
		m.charge(stat.Blocks*512, stat.Nlink > 1, id)
		return
	}
	child, err := unix.Openat(dirFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if !gone(err) {
			m.note(err)
		}
		return
	}

	if err := unix.Fstat(child, &stat); err != nil || stat.Dev != w.device {
		unix.Close(child)
		if err == nil {
			w.otherDevice(name)
		}
		return
	}
	w.directory(child, &stat, append(path[:len(path):len(path)], name))
}

func scratchFileID(info os.FileInfo) (fileID, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{device: stat.Dev, inode: stat.Ino}, true
}
