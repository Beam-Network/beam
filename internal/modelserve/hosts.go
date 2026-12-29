package modelserve

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

type ContainerUser struct {
	UID int
	GID int

	Owner *FileOwner

	UIDMap, GIDMap string
}

type FileOwner struct {
	UID int
	GID int
}

func (user *ContainerUser) effective() *ContainerUser {
	if user == nil || user.UID < 0 || user.GID < 0 {
		return nil
	}
	pinned := user.UIDMap != "" && user.GIDMap != ""
	root := os.Geteuid() == 0
	if !root && !pinned {
		return nil
	}
	copied := *user
	if user.Owner != nil {
		owner := *user.Owner
		copied.Owner = &owner
	}
	if !root {
		copied.Owner = &FileOwner{UID: os.Getuid(), GID: os.Getgid()}
	}
	return &copied
}

func (user *ContainerUser) fileOwner() (int, int) {
	if user.Owner != nil {
		return user.Owner.UID, user.Owner.GID
	}
	return user.UID, user.GID
}

func (user *ContainerUser) usernsArgs() []string {
	if user == nil || user.UIDMap == "" || user.GIDMap == "" {
		return nil
	}
	return []string{"--uidmap=" + user.UIDMap, "--gidmap=" + user.GIDMap}
}

func (user *ContainerUser) arg() string {
	if user == nil {
		return ""
	}
	return strconv.Itoa(user.UID) + ":" + strconv.Itoa(user.GID)
}

func (user *ContainerUser) handOver(paths ...string) error {
	if user == nil {
		return nil
	}
	uid, gid := user.fileOwner()
	for _, root := range paths {
		if root == "" {
			continue
		}
		err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(path, uid, gid)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (user *ContainerUser) shareReadOnly(paths ...string) error {
	if user == nil {
		return nil
	}
	userUID, _ := user.fileOwner()
	reclaim := os.Geteuid() == 0 && userUID != os.Geteuid()
	for _, root := range paths {
		if root == "" {
			continue
		}
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil {
				err = shareEntryReadOnly(path, entry, reclaim, userUID)
			}
			if errors.Is(err, fs.ErrNotExist) && path != root {
				return nil
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func shareEntryReadOnly(path string, entry fs.DirEntry, reclaim bool, userUID int) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if owner, known := fileUID(info); reclaim && known && owner == userUID {
		if err := os.Lchown(path, os.Geteuid(), os.Getegid()); err != nil {
			return err
		}
	}
	readable, keep := fs.FileMode(0o444), fs.FileMode(0)
	switch {
	case entry.IsDir():
		readable, keep = 0o555, fs.ModeSetgid|fs.ModeSticky
	case !entry.Type().IsRegular():
		return nil
	}
	mode := info.Mode()
	current := mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	want := (mode.Perm()|readable)&^0o022 | mode&keep
	if want == current {
		return nil
	}
	return os.Chmod(path, want)
}
