package personal

import (
	"errors"
	"fmt"
	"strings"
)

// FileOutput identifies one exact artifact produced by a job in a task's first
// batch. The order in FileDeliveryPlan.Files is the delivery order.
type FileOutput struct {
	Job  string `json:"job" jsonschema:"description=Key of the first-batch job that exports this file."`
	Name string `json:"name" jsonschema:"description=Exact filename exported by that job."`
}

// FileDeliveryPlan freezes the files selected for delivery and, when present,
// the shared artifact that all dependent delivery jobs must consume.
type FileDeliveryPlan struct {
	FilesOnly   bool         `json:"files_only,omitempty" jsonschema:"description=Set true when the listed files are the entire requested deliverable. Leave false for additional text reports or changes to the fact directory."`
	SharedInput *FileOutput  `json:"shared_input,omitempty" jsonschema:"description=Optional shared artifact. Every job producing a listed delivery file must directly consume this exact artifact and must not directly consume the original attachment."`
	Files       []FileOutput `json:"files" jsonschema:"description=Required ordered list of files to deliver. Internal artifacts must not be listed."`
}

// Validate checks the parts of a file delivery plan that do not depend on the
// task's frozen first-batch jobs.
func (p FileDeliveryPlan) Validate() error {
	if len(p.Files) == 0 {
		return errors.New("personal: file delivery plan must select at least one file")
	}
	if p.SharedInput != nil {
		if err := p.SharedInput.validate(); err != nil {
			return fmt.Errorf("personal: invalid shared input: %w", err)
		}
	}
	seen := make(map[FileOutput]bool, len(p.Files))
	for i, file := range p.Files {
		if err := file.validate(); err != nil {
			return fmt.Errorf("personal: invalid delivery file %d: %w", i, err)
		}
		if seen[file] {
			return fmt.Errorf("personal: duplicate delivery file %q from job %q", file.Name, file.Job)
		}
		seen[file] = true
	}
	return nil
}

func (f FileOutput) validate() error {
	if strings.TrimSpace(f.Job) == "" || strings.TrimSpace(f.Job) != f.Job {
		return errors.New("job key is required without surrounding whitespace")
	}
	if f.Name == "" || SafeAttachmentName(f.Name) != f.Name || strings.ContainsAny(f.Name, `/\\`) {
		return errors.New("filename must be a safe basename")
	}
	return nil
}
