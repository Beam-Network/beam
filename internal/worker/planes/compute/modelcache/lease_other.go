//go:build !unix

package modelcache

import "os"

func tryLock(*os.File, bool) (bool, error) { return true, nil }

func fileID(os.FileInfo) (uint64, uint64, bool) { return 0, 0, false }
