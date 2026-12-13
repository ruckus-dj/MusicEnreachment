package jobs

import (
	"encoding/json"

	"github.com/riverqueue/river/rivertype"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

func readDeliveryDiagnostic(job *rivertype.JobRow, actualAttempt int) (deliveryDiagnostic, bool) {
	var metadata struct {
		Output json.RawMessage `json:"output"`
	}
	if job.AttemptedAt == nil || json.Unmarshal(job.Metadata, &metadata) != nil {
		return deliveryDiagnostic{}, false
	}
	output, ok := deliverydiagnostic.DecodeOutput(metadata.Output, *job.AttemptedAt, actualAttempt)
	if ok {
		object := diagnosticWorkObject(job)
		if object == nil || output.Object == nil || *output.Object != *object {
			output.Object = nil
		}
	}
	return output, ok
}
