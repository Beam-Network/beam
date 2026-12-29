package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	planeCgroupsOn   = "on"
	planeCgroupsAuto = "auto"
	planeCgroupsOff  = "off"
)

const minPlaneCPUMillis = 10

const defaultPlaneDrainTimeout = 30 * time.Minute

type planeOperatorFlags struct {
	planes string

	memory, cpu string

	cgroups      string
	drainTimeout time.Duration

	off          map[string]bool
	memoryLimits map[string]int64
	cpuLimits    map[string]int64
}

func registerPlaneOperatorFlags(flags *flag.FlagSet) *planeOperatorFlags {
	f := &planeOperatorFlags{}
	flags.StringVar(&f.planes, "planes", os.Getenv("BEAM_WORKER_PLANES"),
		"planes to start disabled, name=off (or on), comma-separated, e.g. media=off,tunnels=off; planes: "+workerPlaneNames()+
			"; a disabled plane advertises nothing and starts no process; a plane process disabled this way can be enabled later (beam-worker plane enable), an integrated one only by a restart")
	flags.StringVar(&f.memory, "plane-memory", os.Getenv("BEAM_WORKER_PLANE_MEMORY"),
		"memory.max of each plane process's cgroup, name=size or name=max, e.g. media=4GiB; default: the Worker's declared memory (--memory-bytes)")
	flags.StringVar(&f.cpu, "plane-cpu", os.Getenv("BEAM_WORKER_PLANE_CPU"),
		"cpu.max of each plane process's cgroup in millicores, name=millis or name=max, e.g. media=4000; default: the Worker's declared CPU (--cpu-millis)")
	flags.StringVar(&f.cgroups, "plane-cgroups", envOrDefault("BEAM_WORKER_PLANE_CGROUPS", planeCgroupsOff),
		"on (or auto): on Linux, when systemd delegated the Worker's cgroup v2 group to it (Delegate=, KillMode=control-group) and it holds only the Worker and its children, each plane process runs in its own cgroup with its memory and CPU caps; off: the planes run in the Worker's cgroup")
	flags.DurationVar(&f.drainTimeout, "plane-drain-timeout", envDurationOrDefault("BEAM_WORKER_PLANE_DRAIN_TIMEOUT", defaultPlaneDrainTimeout),
		"how long a drained plane (beam-worker plane drain) lets its workloads end before it is stopped")
	return f
}

func (f *planeOperatorFlags) parse() error {
	if f.cgroups != planeCgroupsOn && f.cgroups != planeCgroupsAuto && f.cgroups != planeCgroupsOff {
		return fmt.Errorf("--plane-cgroups must be %s, %s or %s", planeCgroupsOn, planeCgroupsAuto, planeCgroupsOff)
	}
	if f.drainTimeout <= 0 {
		return errors.New("--plane-drain-timeout must be positive")
	}
	f.off = map[string]bool{}
	err := parsePlaneList("--planes", f.planes, func(name, value string) error {
		switch strings.ToLower(value) {
		case "off":
			f.off[name] = true
		case "on":
			delete(f.off, name)
		default:
			return fmt.Errorf("%s=%s: want on or off", name, value)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if f.memoryLimits, err = parsePlaneLimits("--plane-memory", f.memory, parseByteSize); err != nil {
		return err
	}
	f.cpuLimits, err = parsePlaneLimits("--plane-cpu", f.cpu, func(value string) (int64, error) {
		millis, err := strconv.ParseInt(value, 10, 64)
		if err != nil || millis < minPlaneCPUMillis {
			return 0, fmt.Errorf("%q is not a number of millicores of at least %d", value, minPlaneCPUMillis)
		}
		return millis, nil
	})
	return err
}

func parsePlaneList(flagName, list string, set func(name, value string) error) error {
	for _, item := range splitList(list) {
		name, value, ok := strings.Cut(item, "=")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || value == "" {
			return fmt.Errorf("%s: %q is not name=value", flagName, item)
		}
		if _, known := findWorkerPlane(name); !known {
			return fmt.Errorf("%s: no plane is named %s (planes: %s)", flagName, name, workerPlaneNames())
		}
		if err := set(name, value); err != nil {
			return fmt.Errorf("%s: %w", flagName, err)
		}
	}
	return nil
}

func parsePlaneLimits(flagName, list string, parse func(string) (int64, error)) (map[string]int64, error) {
	limits := map[string]int64{}
	err := parsePlaneList(flagName, list, func(name, value string) error {
		if strings.EqualFold(value, "max") {
			limits[name] = -1
			return nil
		}
		parsed, err := parse(value)
		if err != nil {
			return fmt.Errorf("%s=%s: %w", name, value, err)
		}
		limits[name] = parsed
		return nil
	})
	return limits, err
}

var byteUnits = []struct {
	suffix string
	factor int64
}{
	{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
	{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000}, {"TB", 1000 * 1000 * 1000 * 1000},
	{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"T", 1 << 40}, {"B", 1},
}

func parseByteSize(value string) (int64, error) {
	number, factor := value, int64(1)
	for _, unit := range byteUnits {
		if trimmed, ok := strings.CutSuffix(value, unit.suffix); ok {
			number, factor = strings.TrimSpace(trimmed), unit.factor
			break
		}
	}
	parsed, err := strconv.ParseFloat(number, 64)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%q is not a positive size (4GiB, 512MiB, bytes)", value)
	}
	bytes := parsed * float64(factor)
	if bytes > float64(1<<62) {
		return 0, fmt.Errorf("%q is too large", value)
	}
	return int64(bytes), nil
}
