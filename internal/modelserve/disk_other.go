//go:build !unix

package modelserve

import "errors"

func freeBytes(string) (int64, error) { return 0, errors.New("free space unknown") }
