//go:build !unix

package serve

import "os"

func tryFlock(*os.File) (bool, error) { return true, nil }
