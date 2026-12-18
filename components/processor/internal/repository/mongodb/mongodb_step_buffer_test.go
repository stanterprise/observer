package mongodb

import (
	"testing"

	m "github.com/stanterprise/observer/internal/models"
)

func TestStepReplayPreservesAttachments(t *testing.T) {
	steps := []*m.StepDocument{{ID: "parent", Steps: []*m.StepDocument{{ID: "child"}}}}
	attachment := map[string]interface{}{"storage": "s3", "storage_key": "run/test/0/child/hash.txt"}
	upsertStepDocument(&steps, &m.StepDocument{ID: "child", ParentStepID: "parent", Attachments: []map[string]interface{}{attachment}})
	// A repeated begin without attachments must not erase the completed payload.
	upsertStepDocument(&steps, &m.StepDocument{ID: "child", ParentStepID: "parent"})
	flushed := cloneStepDocuments(steps)
	child := findStepDocument(flushed, "child")
	if child == nil || len(child.Attachments) != 1 || child.Attachments[0]["storage_key"] != attachment["storage_key"] {
		t.Fatalf("step replay lost attachment metadata: %+v", child)
	}
}
