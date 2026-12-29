//go:build !unix

package modelserve

import "os"

func hardLinked(os.FileInfo) bool { return false }
