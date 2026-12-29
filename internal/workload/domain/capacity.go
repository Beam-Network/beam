package domain

import (
	"errors"
	"math"
	"time"
)

const (
	ContainerWorkloadLabel = "beam.worker.workload"
	ContainerAttemptLabel  = "beam.worker.attempt"
)

const ProgressReservation = "worker_reservation"

type Reservation struct {
	CPUMillis   int64 `json:"cpu_millis"`
	MemoryBytes int64 `json:"memory_bytes"`
}

const (
	DeclaredDetected = "detected"
	DeclaredFlags    = "flags"
)

const (
	MaxUsageWorkloads = 256
	MaxUsageGPUs      = 64
)

type DeclaredCapacity struct {
	Resources Resources `json:"resources"`

	Source string `json:"source"`

	Host Resources `json:"host"`

	Reserve Resources `json:"reserve"`

	Capped  []string `json:"capped,omitempty"`
	Clamped []string `json:"clamped,omitempty"`

	GPUs       []GPUDevice `json:"gpus,omitempty"`
	DetectedAt time.Time   `json:"detected_at"`
}

type GPUDevice struct {
	Index     int    `json:"index"`
	Model     string `json:"model"`
	VRAMBytes int64  `json:"vram_bytes"`
}

type Usage struct {
	SampledAt time.Time `json:"sampled_at"`

	WindowMillis int64           `json:"window_ms,omitempty"`
	Host         *HostUsage      `json:"host,omitempty"`
	Workloads    []WorkloadUsage `json:"workloads,omitempty"`
}

type HostUsage struct {
	MemoryTotalBytes     int64 `json:"memory_total_bytes"`
	MemoryUsedBytes      int64 `json:"memory_used_bytes"`
	MemoryAvailableBytes int64 `json:"memory_available_bytes"`
	CPUs                 int64 `json:"cpus"`

	CPUMillis int64 `json:"cpu_millis"`

	ScratchFreeBytes int64 `json:"scratch_free_bytes,omitempty"`

	OOMKills int64 `json:"oom_kills"`

	Pressure *Pressure  `json:"pressure,omitempty"`
	GPUs     []GPUUsage `json:"gpus,omitempty"`
}

type Pressure struct {
	Memory PressureStall `json:"memory"`
	CPU    PressureStall `json:"cpu"`
	IO     PressureStall `json:"io"`
}

type PressureStall struct {
	SomeAvg10 float64 `json:"some_avg10"`
	SomeAvg60 float64 `json:"some_avg60"`
	FullAvg10 float64 `json:"full_avg10"`
	FullAvg60 float64 `json:"full_avg60"`
}

type GPUUsage struct {
	Index              int   `json:"index"`
	MemoryUsedBytes    int64 `json:"memory_used_bytes"`
	MemoryTotalBytes   int64 `json:"memory_total_bytes"`
	UtilizationPercent int64 `json:"utilization_percent"`
}

type WorkloadUsage struct {
	WorkloadID string `json:"workload_id"`
	AttemptID  string `json:"attempt_id"`
	Containers int    `json:"containers"`

	MemoryBytes        int64 `json:"memory_bytes"`
	MemoryCurrentBytes int64 `json:"memory_current_bytes"`

	MemoryPeakBytes int64 `json:"memory_peak_bytes"`

	MemoryLimitBytes int64 `json:"memory_limit_bytes,omitempty"`

	CPUMillis           int64 `json:"cpu_millis"`
	CPUUsageMicros      int64 `json:"cpu_usage_usec"`
	CPUThrottledMicros  int64 `json:"cpu_throttled_usec"`
	CPUThrottledPeriods int64 `json:"cpu_throttled_periods"`

	OOMKills int64 `json:"oom_kills"`

	LimitOOMs      *int64 `json:"limit_ooms,omitempty"`
	UnreadOOMKills int64  `json:"unread_oom_kills,omitempty"`

	VRAMBytes int64 `json:"vram_bytes,omitempty"`

	Ended bool `json:"ended,omitempty"`
}

func (d DeclaredCapacity) Validate() error {
	if err := d.Resources.Validate(); err != nil {
		return err
	}
	if err := d.Host.Validate(); err != nil {
		return err
	}
	if err := d.Reserve.Validate(); err != nil {
		return err
	}
	if d.Source != "" && d.Source != DeclaredDetected && d.Source != DeclaredFlags {
		return errors.New("unknown declared capacity source")
	}
	if len(d.GPUs) > MaxUsageGPUs || len(d.Capped) > 16 || len(d.Clamped) > 16 {
		return errors.New("declared capacity lists too many entries")
	}
	return nil
}

func (u Usage) Validate() error {
	if len(u.Workloads) > MaxUsageWorkloads || u.WindowMillis < 0 {
		return errors.New("usage report is out of bounds")
	}
	if host := u.Host; host != nil {
		if host.MemoryTotalBytes < 0 || host.MemoryUsedBytes < 0 || host.MemoryAvailableBytes < 0 || host.CPUs < 0 ||
			host.CPUMillis < 0 || host.ScratchFreeBytes < 0 || host.OOMKills < 0 || len(host.GPUs) > MaxUsageGPUs {
			return errors.New("host usage is out of bounds")
		}
		if pressure := host.Pressure; pressure != nil {
			for _, stall := range []PressureStall{pressure.Memory, pressure.CPU, pressure.IO} {
				for _, value := range []float64{stall.SomeAvg10, stall.SomeAvg60, stall.FullAvg10, stall.FullAvg60} {
					if value < 0 || value > 100 || math.IsNaN(value) {
						return errors.New("pressure is out of bounds")
					}
				}
			}
		}
	}
	for _, workload := range u.Workloads {
		if workload.WorkloadID == "" || workload.AttemptID == "" || workload.Containers < 0 ||
			workload.MemoryBytes < 0 || workload.MemoryCurrentBytes < 0 || workload.MemoryPeakBytes < 0 ||
			workload.MemoryLimitBytes < 0 || workload.CPUMillis < 0 || workload.CPUUsageMicros < 0 ||
			workload.CPUThrottledMicros < 0 || workload.CPUThrottledPeriods < 0 || workload.OOMKills < 0 ||
			(workload.LimitOOMs != nil && *workload.LimitOOMs < 0) || workload.UnreadOOMKills < 0 ||
			workload.VRAMBytes < 0 {
			return errors.New("workload usage is out of bounds")
		}
	}
	return nil
}
