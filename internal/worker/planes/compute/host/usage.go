package host

import (
	"strings"

	"github.com/Beam-Network/beam/internal/resources/measure"
	"github.com/Beam-Network/beam/internal/workload/domain"
)

func workloadLabels(workloadID, attemptID string) []string {
	if workloadID == "" || attemptID == "" || strings.ContainsAny(workloadID+attemptID, "\x00\r\n") {
		return nil
	}
	return []string{"--label=" + domain.ContainerWorkloadLabel + "=" + workloadID,
		"--label=" + domain.ContainerAttemptLabel + "=" + attemptID}
}

func MeasuredWorkload(spec domain.Spec, ended bool) measure.Workload {
	workload := measure.Workload{WorkloadID: spec.WorkloadID, AttemptID: spec.AttemptID, Ended: ended}
	if spec.Kind == domain.KindRunSeat {
		if seat, err := DecodeSeat(spec); err == nil && seat.Serve != nil {
			workload.ServeAgent = LabelSafe(seat.AttemptID)
		}
	}
	return workload
}

func LabelSafe(value string) string {
	var out strings.Builder
	for _, r := range value {
		if r == '_' || r == '-' || r == '.' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			out.WriteRune(r)
		}
	}
	return out.String()
}
