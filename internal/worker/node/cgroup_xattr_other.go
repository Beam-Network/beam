//go:build !linux

package node

func delegatedByXattr(string) (bool, error) { return false, nil }
