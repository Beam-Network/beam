package modelcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/Beam-Network/beam/internal/modelserve"
	"github.com/Beam-Network/beam/internal/worker/planes/compute/serve"
)

func complete(target string, file modelserve.ModelFile) bool {
	info, err := os.Lstat(target)
	if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
		return false
	}
	marker, err := os.ReadFile(target + ".sha256")
	return err == nil && strings.TrimSpace(string(marker)) == file.SHA256
}

func missingFiles(directory string, files []modelserve.ModelFile) []modelserve.ModelFile {
	var missing []modelserve.ModelFile
	for _, file := range files {
		target := filepath.Join(directory, filepath.FromSlash(file.Path))
		if file.SHA256 != "" {
			if !complete(target, file) {
				missing = append(missing, file)
			}
			continue
		}
		if info, err := os.Stat(target); err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			missing = append(missing, file)
		}
	}
	return missing
}

func (c *Cache) markPath(scope, digest string) string {
	return filepath.Join(c.root, verifiedFolder, filepath.FromSlash(scope), digest)
}

func stamp(info os.FileInfo) string {
	_, inode, _ := fileID(info)
	return fmt.Sprintf("%d %d %d", info.Size(), info.ModTime().UnixNano(), inode)
}

func (c *Cache) markVerified(scope, digest string) {
	info, err := os.Lstat(c.blobPath(scope, digest))
	if err != nil {
		return
	}
	mark := c.markPath(scope, digest)
	if err := os.MkdirAll(filepath.Dir(mark), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(mark, []byte(stamp(info)), 0o600)
}

func (c *Cache) verified(scope, digest string, info os.FileInfo) bool {
	mark, err := os.ReadFile(c.markPath(scope, digest))
	return err == nil && string(mark) == stamp(info)
}

func (c *Cache) dropBlob(scope, digest string) {
	_ = os.Remove(c.blobPath(scope, digest))
	_ = os.Remove(c.markPath(scope, digest))
}

func (c *Cache) verifyBlob(ctx context.Context, scope, digest string, size int64) (bool, error) {
	blob := c.blobPath(scope, digest)
	info, err := os.Lstat(blob)
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	if info.Size() != size {
		c.dropBlob(scope, digest)
		return false, nil
	}
	sum, err := hashFile(ctx, blob)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, nil
	}
	if sum != digest {
		c.log("model cache: a blob does not match its sha256 %s: dropped", digest)
		c.dropBlob(scope, digest)
		return false, nil
	}
	c.markVerified(scope, digest)
	return true, nil
}

func (c *Cache) check(ctx context.Context, directory string, files []modelserve.ModelFile, scope, name string) error {
	for _, file := range files {
		if !digestPattern.MatchString(file.SHA256) {
			continue
		}
		target := filepath.Join(directory, filepath.FromSlash(file.Path))
		if !complete(target, file) {
			continue
		}
		info, err := os.Lstat(target)
		if err != nil {
			continue
		}
		held, err := os.Lstat(c.blobPath(scope, file.SHA256))
		if err != nil || !os.SameFile(info, held) || c.verified(scope, file.SHA256, held) {
			continue
		}
		ok, err := c.verifyBlob(ctx, scope, file.SHA256, file.Size)
		if err != nil {
			return err
		}
		if !ok {
			c.log("model cache: %s: %s was damaged, downloading it again", name, file.Path)
			_ = os.Remove(target)
			_ = os.Remove(target + ".sha256")
		}
	}
	return nil
}

func (c *Cache) materialize(ctx context.Context, directory string, files []modelserve.ModelFile, scope string, trusted map[string]bool) (int, error) {
	linked := 0
	for _, file := range files {
		if !digestPattern.MatchString(file.SHA256) {
			continue
		}
		target := filepath.Join(directory, filepath.FromSlash(file.Path))
		if complete(target, file) {
			continue
		}
		blob := c.blobPath(scope, file.SHA256)
		info, err := os.Lstat(blob)
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			continue
		}
		if !trusted[file.SHA256] {
			ok, err := c.verifyBlob(ctx, scope, file.SHA256, file.Size)
			if err != nil {
				return linked, err
			}
			if !ok {
				continue
			}
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			continue
		}
		if err := replaceWithLink(blob, target); err != nil {
			continue
		}
		if err := os.WriteFile(target+".sha256", []byte(file.SHA256+"\n"), 0o600); err != nil {
			continue
		}
		_ = os.Remove(target + ".partial")
		linked++
	}
	return linked, nil
}

func (c *Cache) ingest(directory string, files []modelserve.ModelFile, scope string, fresh map[string]bool, name string) []modelserve.ModelFile {
	var deferred []modelserve.ModelFile
	for _, file := range files {
		if !digestPattern.MatchString(file.SHA256) {
			continue
		}
		target := filepath.Join(directory, filepath.FromSlash(file.Path))
		if !complete(target, file) {
			continue
		}
		info, err := os.Lstat(target)
		if err != nil {
			continue
		}
		held, err := os.Lstat(c.blobPath(scope, file.SHA256))
		if err == nil && os.SameFile(info, held) {
			continue
		}
		if !fresh[file.Path] {
			deferred = append(deferred, file)
			continue
		}
		c.keep(target, file, scope, name, err == nil && held.Mode().IsRegular() && held.Size() == file.Size && c.verified(scope, file.SHA256, held))
	}
	return deferred
}

func (c *Cache) keep(target string, file modelserve.ModelFile, scope, name string, useBlob bool) {
	blob := c.blobPath(scope, file.SHA256)
	if useBlob {
		if err := replaceWithLink(blob, target); err != nil {
			c.log("model cache: %s: link %s to its blob: %v", name, file.Path, err)
		}
		return
	}
	if err := seal(target); err != nil {
		c.log("model cache: %s: seal %s: %v", name, file.Path, err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
		c.log("model cache: %v", err)
		return
	}
	_ = os.Remove(c.markPath(scope, file.SHA256))
	if err := replaceWithLink(target, blob); err != nil {
		c.log("model cache: %s: keep %s as a blob: %v", name, file.Path, err)
		return
	}
	c.markVerified(scope, file.SHA256)
}

func (c *Cache) adopt(directory string, files []modelserve.ModelFile, scope, name string) {
	defer c.background.Done()
	ctx := context.Background()
	release, err := c.lease(ctx, directory, false)
	if err != nil {
		return
	}
	defer release()
	for _, file := range files {
		target := filepath.Join(directory, filepath.FromSlash(file.Path))
		sum, err := hashFile(ctx, target)
		if err != nil {
			continue
		}
		if sum != file.SHA256 {
			c.log("model cache: %s: %s does not match its sha256: the next seat downloads it again", name, file.Path)
			if unlock, err := serve.LockServeKey(ctx, filepath.Join(c.root, locksFolder), directory, true); err == nil {
				_ = os.Remove(target + ".sha256")
				unlock()
			}
			continue
		}
		held, err := os.Lstat(c.blobPath(scope, file.SHA256))
		c.keep(target, file, scope, name, err == nil && held.Mode().IsRegular() && held.Size() == file.Size && c.verified(scope, file.SHA256, held))
	}
}

func seal(name string) error {
	if os.Geteuid() == 0 {
		if err := os.Lchown(name, os.Geteuid(), os.Getegid()); err != nil {
			return err
		}
	}
	return os.Chmod(name, 0o444)
}

func Seal(directory string) error {
	return filepath.WalkDir(directory, func(name string, item fs.DirEntry, err error) error {
		if err != nil || !item.Type().IsRegular() {
			return err
		}
		return seal(name)
	})
}

var linkSequence atomic.Uint64

const linkSuffix = ".link-"

func replaceWithLink(source, target string) error {
	temporary := fmt.Sprintf("%s%s%d-%d", target, linkSuffix, os.Getpid(), linkSequence.Add(1))
	if err := os.Link(source, temporary); err != nil {
		return err
	}
	if err := os.Rename(temporary, target); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

const hashChunk = 4 << 20

func hashFile(ctx context.Context, name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		written, err := io.CopyN(hasher, file, hashChunk)
		if err == io.EOF || (err == nil && written < hashChunk) {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
