package ingestion

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestParseJob(t *testing.T) {
	jobID := uuid.New()
	documentID := uuid.New()
	versionID := uuid.New()

	tests := []struct {
		name    string
		payload any
		wantErr bool
	}{
		{
			name: "valid payload",
			payload: map[string]string{
				"job_id":      jobID.String(),
				"document_id": documentID.String(),
				"version_id":  versionID.String(),
			},
		},
		{
			name: "missing version ID",
			payload: map[string]string{
				"job_id":      jobID.String(),
				"document_id": documentID.String(),
			},
			wantErr: true,
		},
		{
			name: "zero job ID",
			payload: map[string]string{
				"job_id":      uuid.Nil.String(),
				"document_id": documentID.String(),
				"version_id":  versionID.String(),
			},
			wantErr: true,
		},
		{
			name:    "invalid JSON",
			payload: "{invalid",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body []byte
			var err error

			if s, ok := tt.payload.(string); ok {
				body = []byte(s)
			} else {
				body, err = json.Marshal(tt.payload)
				if err != nil {
					t.Fatal(err)
				}
			}

			got, err := ParseJob(body)

			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseJob() error = %v, wantErr %v", err, tt.wantErr)
			}

			if err == nil {
				if got.JobID != jobID ||
					got.DocumentID != documentID ||
					got.DocumentVersionID != versionID {
					t.Fatalf("unexpected parsed job: %+v", got)
				}
			}
		})
	}
}
