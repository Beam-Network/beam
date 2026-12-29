//go:build !darwin && !linux

package modelserve

func totalMemory() uint64 { return 0 }
