package jobs

import (
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

func TestSourceAnalysisExecutionGroupOrdersSteps(t *testing.T) {
	workID := uuid.New()
	executions := []persistence.SourceAnalysisExecution{
		{Work: persistence.SourceAnalysisWork{ID: workID}, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepFingerprint)}},
		{Work: persistence.SourceAnalysisWork{ID: workID}, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepProbe)}},
		{Work: persistence.SourceAnalysisWork{ID: workID}, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepSHA256)}},
		{Work: persistence.SourceAnalysisWork{ID: workID}, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepMetadata)}},
	}

	group, err := sourceAnalysisExecutionGroup(executions)
	if err != nil {
		t.Fatalf("group executions: %v", err)
	}
	want := []string{
		string(persistence.SourceStepSHA256),
		string(persistence.SourceStepProbe),
		string(persistence.SourceStepFingerprint),
		string(persistence.SourceStepMetadata),
	}
	if len(group) != len(want) {
		t.Fatalf("group has %d executions, want %d", len(group), len(want))
	}
	for index, execution := range group {
		if got := execution.Step.Step; got != want[index] {
			t.Fatalf("step %d = %q, want %q", index, got, want[index])
		}
		if execution.Work.ID != workID {
			t.Fatalf("step %d belongs to work %s, want %s", index, execution.Work.ID, workID)
		}
	}
}

func TestSourceAnalysisExecutionGroupRejectsMultipleWorkItems(t *testing.T) {
	executions := []persistence.SourceAnalysisExecution{
		{Work: persistence.SourceAnalysisWork{ID: uuid.New()}, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepSHA256)}},
		{Work: persistence.SourceAnalysisWork{ID: uuid.New()}, Step: persistence.SourceAnalysisStep{Step: string(persistence.SourceStepProbe)}},
	}

	if _, err := sourceAnalysisExecutionGroup(executions); err == nil {
		t.Fatal("delivery spanning multiple work items was accepted")
	}
}

func TestSourceAnalysisExecutionGroupRejectsEmptyDelivery(t *testing.T) {
	if _, err := sourceAnalysisExecutionGroup(nil); err == nil {
		t.Fatal("empty delivery was accepted")
	}
}
