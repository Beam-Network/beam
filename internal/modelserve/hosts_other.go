//go:build !unix

package modelserve

import "os"

func fileUID(os.FileInfo) (int, bool) { return 0, false }
