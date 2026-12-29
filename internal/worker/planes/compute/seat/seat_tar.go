package seat

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const TarMediaType = "application/x-tar"

const seatTarMaxEntries = 100_000

func packDirectory(root, target string) error {
	var names []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if !entry.Type().IsRegular() && !entry.IsDir() {
			return fmt.Errorf("%s is not a regular file or a directory", entry.Name())
		}
		if len(names) == seatTarMaxEntries {
			return fmt.Errorf("an output holds at most %d files", seatTarMaxEntries)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		names = append(names, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(names)
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writer := tar.NewWriter(file)
	epoch := time.Unix(0, 0).UTC()
	for _, name := range names {
		path := filepath.Join(root, filepath.FromSlash(name))
		info, err := os.Lstat(path)
		if err != nil {
			return errors.Join(err, file.Close())
		}
		header := &tar.Header{Name: name, ModTime: epoch, Format: tar.FormatPAX}
		if info.IsDir() {
			header.Typeflag, header.Name, header.Mode = tar.TypeDir, name+"/", 0o755
		} else {
			header.Typeflag, header.Mode, header.Size = tar.TypeReg, 0o644, info.Size()
		}
		if err := writer.WriteHeader(header); err != nil {
			return errors.Join(err, file.Close())
		}
		if info.IsDir() {
			continue
		}
		if err := copyInto(writer, path, info.Size()); err != nil {
			return errors.Join(err, file.Close())
		}
	}
	return errors.Join(writer.Close(), file.Close())
}

func copyInto(writer io.Writer, path string, size int64) error {
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer source.Close()
	_, err = io.CopyN(writer, source, size)
	return err
}

func (s *seatHost) storeOutput(path string, move bool) (string, int64, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, "", err
	}
	if !info.IsDir() {
		digest, size, err := s.storeArtifact(path, move)
		return digest, size, "", err
	}
	temporary, err := os.CreateTemp(s.artifacts, ".pack-*")
	if err != nil {
		return "", 0, "", err
	}
	name := temporary.Name()
	_ = temporary.Close()
	_ = os.Remove(name)
	defer os.Remove(name)
	if err := packDirectory(path, name); err != nil {
		return "", 0, "", fmt.Errorf("pack the output directory: %w", err)
	}
	digest, size, err := s.storeArtifact(name, true)
	return digest, size, TarMediaType, err
}
