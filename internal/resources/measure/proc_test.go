package measure

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeRoots(t *testing.T) (proc, cgroup string) {
	t.Helper()
	proc, cgroup = t.TempDir(), t.TempDir()
	previousProc, previousCgroup := procRoot, cgroupRoot
	procRoot, cgroupRoot = proc, cgroup
	t.Cleanup(func() { procRoot, cgroupRoot = previousProc, previousCgroup })
	return proc, cgroup
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func psi(avg60 string) string {
	return "some avg10=1.00 avg60=" + avg60 + " avg300=0.00 total=100\n" +
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
}

func TestPressureIsTheCgroupNamespaceRoots(t *testing.T) {
	proc, cgroup := fakeRoots(t)
	for _, name := range []string{"memory", "cpu", "io"} {

		writeFile(t, filepath.Join(proc, "pressure", name), psi("90.00"))
	}
	writeFile(t, filepath.Join(cgroup, "memory.pressure"), psi("1.50"))
	writeFile(t, filepath.Join(cgroup, "cpu.pressure"), psi("2.50"))
	writeFile(t, filepath.Join(cgroup, "io.pressure"), psi("3.50"))

	pressure := readPressure()
	if pressure == nil {
		t.Fatal("no pressure read")
	}
	if pressure.Memory.SomeAvg60 != 1.5 || pressure.CPU.SomeAvg60 != 2.5 || pressure.IO.SomeAvg60 != 3.5 {
		t.Fatalf("pressure = %+v, want the cgroup root's 1.5/2.5/3.5", pressure)
	}
	if pressure.CPU.SomeAvg10 != 1 {
		t.Fatalf("cpu some avg10 = %v, want 1", pressure.CPU.SomeAvg10)
	}
}

func TestPressureNeedsEveryCgroupRootFile(t *testing.T) {
	proc, cgroup := fakeRoots(t)
	for _, name := range []string{"memory", "cpu", "io"} {
		writeFile(t, filepath.Join(proc, "pressure", name), psi("90.00"))
	}
	writeFile(t, filepath.Join(cgroup, "memory.pressure"), psi("1.50"))
	writeFile(t, filepath.Join(cgroup, "cpu.pressure"), psi("2.50"))

	if pressure := readPressure(); pressure != nil {
		t.Fatalf("pressure = %+v, want nil without io.pressure", pressure)
	}
}

func TestOOMKillsOfAContainerCgroupNamespace(t *testing.T) {
	proc, cgroup := fakeRoots(t)
	writeFile(t, filepath.Join(proc, "vmstat"), "pgfault 12\noom_kill 41\n")
	writeFile(t, filepath.Join(cgroup, "memory.events"), "low 0\nhigh 0\nmax 2\noom 1\noom_kill 3\noom_group_kill 0\n")

	kills, ok := readOOMKills()
	if !ok || kills != 3 {
		t.Fatalf("oom kills = %d, %v; want the container's 3", kills, ok)
	}
}

func TestOOMKillsOnTheHostRootCgroup(t *testing.T) {
	proc, _ := fakeRoots(t)
	writeFile(t, filepath.Join(proc, "vmstat"), "pgfault 12\noom_kill 41\n")

	kills, ok := readOOMKills()
	if !ok || kills != 41 {
		t.Fatalf("oom kills = %d, %v; want the kernel's 41", kills, ok)
	}
}
