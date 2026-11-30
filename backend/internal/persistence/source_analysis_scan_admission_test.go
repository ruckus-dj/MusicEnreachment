package persistence

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
)

func TestEnumeratedSourceAnalysisJobIDsMapByEncodedOperation(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	results := []*rivertype.JobInsertResult{
		{Job: &rivertype.JobRow{ID: 17, EncodedArgs: []byte(fmt.Sprintf(`{"operation_id":%q}`, second))}},
		{Job: &rivertype.JobRow{ID: 11, EncodedArgs: []byte(fmt.Sprintf(`{"operation_id":%q}`, first))}},
	}
	got, err := enumeratedSourceAnalysisJobIDs(results)
	if err != nil {
		t.Fatal(err)
	}
	if got[first] != 11 || got[second] != 17 {
		t.Fatalf("job ids = %v, want %s=11 and %s=17", got, first, second)
	}
}

func TestEnumeratedSourceAnalysisJobIDsRejectInvalidIdentity(t *testing.T) {
	valid := uuid.New()
	for name, results := range map[string][]*rivertype.JobInsertResult{
		"duplicate operation": {
			{Job: &rivertype.JobRow{ID: 1, EncodedArgs: []byte(fmt.Sprintf(`{"operation_id":%q}`, valid))}},
			{Job: &rivertype.JobRow{ID: 2, EncodedArgs: []byte(fmt.Sprintf(`{"operation_id":%q}`, valid))}},
		},
		"missing operation": {
			{Job: &rivertype.JobRow{ID: 1, EncodedArgs: []byte(`{}`)}},
		},
		"missing job": {
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := enumeratedSourceAnalysisJobIDs(results); err == nil {
				t.Fatal("expected an invalid River result to be rejected")
			}
		})
	}
}
