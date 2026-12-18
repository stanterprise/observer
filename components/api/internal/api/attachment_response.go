package api

import (
	"encoding/json"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
)

func stripRunAttachmentBodies(run *m.TestRun) error {
	if run == nil {
		return nil
	}
	for _, test := range run.Tests {
		if err := stripTestAttachmentBodies(test); err != nil {
			return err
		}
	}
	var stripSuites func([]*m.Suite) error
	stripSuites = func(suites []*m.Suite) error {
		for _, suite := range suites {
			for _, test := range suite.Tests {
				if err := stripTestAttachmentBodies(test); err != nil {
					return err
				}
			}
			if err := stripSuites(suite.Suites); err != nil {
				return err
			}
		}
		return nil
	}
	return stripSuites(run.Suites)
}

func stripTestAttachmentBodies(test *m.Test) error {
	if test == nil {
		return nil
	}
	for i := range test.Attempts {
		attempt := &test.Attempts[i]
		attempt.Attachments = nil
		for _, failure := range attempt.Failures {
			if failure != nil {
				failure.Attachments = nil
			}
		}
		for _, errorDoc := range attempt.Errors {
			if errorDoc != nil {
				errorDoc.Attachments = nil
			}
		}
		if attempt.Steps == nil {
			continue
		}
		var steps []*m.StepDocument
		if err := json.Unmarshal(*attempt.Steps, &steps); err != nil {
			return fmt.Errorf("decode test steps while removing attachment bodies: %w", err)
		}
		stripStepAttachments(steps)
		raw, err := m.StepFromDocuments(steps)
		if err != nil {
			return fmt.Errorf("encode test steps without attachment bodies: %w", err)
		}
		attempt.Steps = raw
	}
	return nil
}

func stripStepAttachments(steps []*m.StepDocument) {
	for _, step := range steps {
		if step == nil {
			continue
		}
		step.Attachments = nil
		for _, key := range []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"} {
			delete(step.Metadata, key)
		}
		stripStepAttachments(step.Steps)
	}
}
