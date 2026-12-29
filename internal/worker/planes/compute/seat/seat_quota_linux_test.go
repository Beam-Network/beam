//go:build linux

package seat

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestScratchCountsTheProgramsInputCopies(t *testing.T) {
	host := quotaHost(t)
	const mib = 1 << 20
	digest := strings.Repeat("e", 64)
	writeFilled(t, filepath.Join(host.artifacts, digest), mib)
	staged := filepath.Join(host.directory, "invocation-1", "inputs", "data", digest)
	if err := os.MkdirAll(filepath.Dir(staged), 0o700); err != nil {
		t.Fatal(err)
	}
	var releases []func()
	if err := host.copyStagedInput(filepath.Join(host.artifacts, digest), staged, &releases); err != nil {
		t.Fatal(err)
	}
	base := measured(t, host, 1<<40).used
	if base > mib+64<<10 {
		t.Fatalf("the staged copy counted twice: %d", base)
	}
	for index := range 8 {
		writeFilled(t, filepath.Join(host.directory, "invocation-1", "inputs", "evil"+strconv.Itoa(index), digest), mib)
	}
	if used := measured(t, host, 1<<40).used; used < base+8*mib {
		t.Fatalf("8 copies the program made: %d bytes, want at least %d", used, base+8*mib)
	}

	if err := os.Chmod(staged, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFilled(t, staged, 2*mib)
	grown := measured(t, host, 1<<40).used
	for _, release := range releases {
		release()
	}
	if forgotten := measured(t, host, 1<<40).used; grown != forgotten || grown < base+10*mib {
		t.Fatalf("a grown staged copy: %d bytes, %d once forgotten", grown, forgotten)
	}
}

func TestScratchFailsClosedOnAnotherDevice(t *testing.T) {
	host := quotaHost(t)
	mount := filepath.Join(host.workspace, "volume")
	if err := os.MkdirAll(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("tmpfs", mount, "tmpfs", 0, "size=1m"); err != nil {
		t.Skipf("no tmpfs mount here: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(mount, 0) })
	measure := measured(t, host, 1<<40)
	if !measure.over() || !strings.Contains(measure.unmeasured, "another device") {
		t.Fatalf("another device: %d bytes, %q", measure.used, measure.unmeasured)
	}
}

func TestScratchChargesAStagedCopysExtraBlocks(t *testing.T) {
	host := quotaHost(t)
	const mib = 1 << 20
	digest := strings.Repeat("f", 64)
	writeFilled(t, filepath.Join(host.artifacts, digest), mib)
	staged := filepath.Join(host.directory, "invocation-1", "inputs", "data", digest)
	stageCopy(t, host, digest, staged)
	base := measured(t, host, 1<<40).used
	file, err := os.OpenFile(staged, os.O_WRONLY, 0)
	if err != nil {
		if err := os.Chmod(staged, 0o600); err != nil {
			t.Fatal(err)
		}
		if file, err = os.OpenFile(staged, os.O_WRONLY, 0); err != nil {
			t.Fatal(err)
		}
	}
	defer file.Close()
	if err := unix.Fallocate(int(file.Fd()), unix.FALLOC_FL_KEEP_SIZE, 0, 16*mib); err != nil {
		t.Skipf("fallocate keeping the size is not supported here: %v", err)
	}
	if info, _ := file.Stat(); info.Size() != mib {
		t.Fatalf("size %d after fallocate", info.Size())
	}
	if used := measured(t, host, 1<<40).used; used < base+15*mib-scratchQuotaEntryBytes {
		t.Fatalf("16 MiB allocated by a staged copy of 1 MiB: %d bytes counted, base %d", used, base)
	}
}

func TestScratchExemptsACopyBeingStaged(t *testing.T) {
	host := quotaHost(t)
	const mib = 1 << 20
	partial := filepath.Join(host.directory, "invocation-1", "inputs", "data", strings.Repeat("a", 64))
	writeFilled(t, partial, mib/2)
	info, err := os.Lstat(partial)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := scratchFileID(info)
	release := host.stageInput(id, 4*mib)
	if used := measured(t, host, 1<<40).used; used > 64<<10 {
		t.Fatalf("a copy halfway: %d bytes counted", used)
	}
	release()
	if used := measured(t, host, 1<<40).used; used < mib/2 {
		t.Fatalf("a released copy: %d bytes counted", used)
	}
}
