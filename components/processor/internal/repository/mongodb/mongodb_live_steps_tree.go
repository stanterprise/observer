package mongodb

import (
	m "github.com/stanterprise/observer/internal/models"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// stepFromLiveDocument resolves the begin and end halves of a live step
// document into the StepDocument the relational store persists. The result
// matches what the legacy read-modify-write buffer produced for the same
// events: begin data first, then non-empty end data on top (status, error,
// errors, duration and attachments are replaced, metadata is merged by key).
// Run, execution, test and attempt come from the buffer key.
func stepFromLiveDocument(key LiveStepKey, doc *m.LiveStepDocument) *m.StepDocument {
	step := &m.StepDocument{
		ID:            doc.StepID,
		RunID:         key.RunID,
		ExecutionID:   key.ExecutionID,
		TestCaseRunID: key.TestID,
		ParentStepID:  doc.ParentStepID,
		Title:         doc.Title,
		Description:   doc.Description,
		StartTime:     doc.StartTime,
		Duration:      doc.BeginDuration,
		Type:          doc.Type,
		Metadata:      mergeMetadataEntries(doc.BeginMetadata, doc.EndMetadata),
		Tags:          doc.Tags,
		WorkerIndex:   doc.WorkerIndex,
		Status:        doc.BeginStatus,
		Category:      doc.Category,
		Location:      doc.Location,
		RetryIndex:    key.AttemptIndex,
		Attachments:   doc.BeginAttachments,
		Error:         doc.BeginError,
		Errors:        doc.BeginErrors,
		CreatedAt:     doc.CreatedAt,
		UpdatedAt:     doc.UpdatedAt,
	}

	if doc.EndStatus != "" {
		step.Status = doc.EndStatus
	}
	if doc.EndError != "" {
		step.Error = doc.EndError
	}
	if len(doc.EndErrors) > 0 {
		step.Errors = doc.EndErrors
	}
	if doc.EndDuration != nil {
		step.Duration = doc.EndDuration
	}
	if len(doc.EndAttachments) > 0 {
		step.Attachments = doc.EndAttachments
	}
	return step
}

// mergeMetadataEntries overlays the end metadata on the begin metadata by key.
// It returns nil when neither half carries metadata.
func mergeMetadataEntries(begin, end []m.LiveStepMetaEntry) map[string]interface{} {
	if len(begin)+len(end) == 0 {
		return nil
	}
	metadata := make(map[string]interface{}, len(begin)+len(end))
	for _, entry := range begin {
		metadata[entry.Key] = normalizeBSONValue(entry.Value)
	}
	for _, entry := range end {
		metadata[entry.Key] = normalizeBSONValue(entry.Value)
	}
	return metadata
}

// normalizeBSONValue converts the documents and arrays the driver decodes into
// an interface{} field (primitive.D, primitive.A) into the plain map and slice
// types the legacy buffer produced, so both serialize to identical JSON.
func normalizeBSONValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case primitive.D:
		out := make(map[string]interface{}, len(typed))
		for _, element := range typed {
			out[element.Key] = normalizeBSONValue(element.Value)
		}
		return out
	case primitive.M:
		out := make(map[string]interface{}, len(typed))
		for key, element := range typed {
			out[key] = normalizeBSONValue(element)
		}
		return out
	case map[string]interface{}:
		out := make(map[string]interface{}, len(typed))
		for key, element := range typed {
			out[key] = normalizeBSONValue(element)
		}
		return out
	case primitive.A:
		out := make([]interface{}, len(typed))
		for i, element := range typed {
			out[i] = normalizeBSONValue(element)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(typed))
		for i, element := range typed {
			out[i] = normalizeBSONValue(element)
		}
		return out
	default:
		return value
	}
}

// stepTree rebuilds the step hierarchy from steps presented in begin order.
// It is a single pass over a parent map: a step is attached to its parent when
// that parent was seen earlier, and becomes a root otherwise (a missing, late
// or self-referencing parent), so no step is ever dropped. Because a parent
// must precede its children the result is acyclic by construction, whatever
// the data.
type stepTree struct {
	byID  map[string]*m.StepDocument
	roots []*m.StepDocument
}

func newStepTree(capacity int) *stepTree {
	return &stepTree{byID: make(map[string]*m.StepDocument, capacity)}
}

// seed registers a pre-built tree (the legacy buffer's steps) so later steps can
// attach to, and merge into, its nodes. The structure is kept as it is.
func (t *stepTree) seed(roots []*m.StepDocument) {
	stack := make([]*m.StepDocument, 0, len(roots))
	for _, root := range roots {
		if root == nil {
			continue
		}
		t.roots = append(t.roots, root)
		stack = append(stack, root)
	}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		t.byID[node.ID] = node
		for _, child := range node.Steps {
			if child != nil {
				stack = append(stack, child)
			}
		}
	}
}

// add places step under its parent, or at the root when the parent is unknown.
// A step whose id is already in the tree (seeded from the legacy buffer) is
// merged into the existing node instead, keeping the node's position.
func (t *stepTree) add(step *m.StepDocument) {
	if existing, ok := t.byID[step.ID]; ok {
		overlayStepDocument(existing, step)
		return
	}

	if parentID := step.ParentStepID; parentID != "" && parentID != step.ID {
		if parent, ok := t.byID[parentID]; ok {
			parent.Steps = append(parent.Steps, step)
			t.byID[step.ID] = step
			return
		}
	}
	t.roots = append(t.roots, step)
	t.byID[step.ID] = step
}

// overlayStepDocument merges source onto an existing node with the same
// non-empty-wins rule the legacy buffer used for repeated step events. The
// node keeps its original creation time and children.
func overlayStepDocument(target, source *m.StepDocument) {
	createdAt := target.CreatedAt
	children := target.Steps
	mergeStepDocument(target, source)
	if !createdAt.IsZero() {
		target.CreatedAt = createdAt
	}
	target.Steps = children
}

// countSteps returns the number of steps in a legacy tree.
func countSteps(roots []*m.StepDocument) int {
	count := 0
	stack := make([]*m.StepDocument, 0, len(roots))
	for _, root := range roots {
		if root != nil {
			stack = append(stack, root)
		}
	}
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		count++
		for _, child := range node.Steps {
			if child != nil {
				stack = append(stack, child)
			}
		}
	}
	return count
}
