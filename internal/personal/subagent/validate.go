package subagent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

var (
	ErrInvalidBatch     = errors.New("invalid delegation batch")
	ErrUnknownReference = errors.New("unknown delegation result reference")
	ErrAttemptLimit     = errors.New("delegation attempt limit exceeded")
)

// FreezeJobs binds each job to the named definition as it exists at dispatch time.
// A supplied Frozen definition is retained, which lets trusted task input carry a
// previously bound role across a Run boundary.
func FreezeJobs(definitions []Definition, jobs []Job) ([]Job, error) {
	registered := make(map[string]Definition, len(definitions))
	for _, definition := range definitions {
		if definition.Name == "" {
			return nil, fmt.Errorf("%w: definition name is empty", ErrInvalidBatch)
		}
		if _, exists := registered[definition.Name]; exists {
			return nil, fmt.Errorf("%w: duplicate definition %q", ErrInvalidBatch, definition.Name)
		}
		registered[definition.Name] = freezeDefinition(definition)
	}

	frozen := cloneJobs(jobs)
	for i := range frozen {
		job := &frozen[i]
		if job.Definition == "" && job.Frozen != nil {
			job.Definition = job.Frozen.Name
		}
		if job.Frozen != nil {
			if job.Frozen.Name != job.Definition {
				return nil, fmt.Errorf("%w: job %q frozen definition %q does not match %q", ErrInvalidBatch, job.Key, job.Frozen.Name, job.Definition)
			}
			definition := freezeDefinition(*job.Frozen)
			if err := validateDefinition(definition); err != nil {
				return nil, fmt.Errorf("%w: job %q: %v", ErrInvalidBatch, job.Key, err)
			}
			job.Frozen = &definition
			continue
		}
		definition, ok := registered[job.Definition]
		if !ok {
			return nil, fmt.Errorf("%w: job %q uses unknown definition %q", ErrInvalidBatch, job.Key, job.Definition)
		}
		job.Frozen = &definition
	}
	if err := ValidateJobs(frozen); err != nil {
		return nil, err
	}
	return frozen, nil
}

const (
	maxJobKeyRunes                = 128
	maxJobTextRunes               = 8_000
	maxJobPromptRunes             = 20_000
	maxDefinitionInstructionRunes = 16_000
	maxDefinitionOutputRunes      = 8_000
)

func ValidateJobs(jobs []Job) error {
	if len(jobs) == 0 {
		return fmt.Errorf("%w: jobs must not be empty", ErrInvalidBatch)
	}
	if len(jobs) > MaxJobsPerAttempt {
		return fmt.Errorf("%w: batch has %d jobs; maximum is %d", ErrAttemptLimit, len(jobs), MaxJobsPerAttempt)
	}

	byKey := make(map[string]int, len(jobs))
	for i, job := range jobs {
		if strings.TrimSpace(job.Key) == "" || strings.TrimSpace(job.Definition) == "" || strings.TrimSpace(job.Goal) == "" || strings.TrimSpace(job.Acceptance) == "" {
			return fmt.Errorf("%w: job %d requires key, definition, goal, and acceptance", ErrInvalidBatch, i)
		}
		if utf8.RuneCountInString(job.Key) > maxJobKeyRunes || utf8.RuneCountInString(job.Goal) > maxJobTextRunes || utf8.RuneCountInString(job.Acceptance) > maxJobTextRunes {
			return fmt.Errorf("%w: job %q key, goal, or acceptance exceeds its text limit", ErrInvalidBatch, job.Key)
		}
		if job.RequireDifferentModels && strings.TrimSpace(job.IndependentGroup) == "" {
			return fmt.Errorf("%w: job %q requires an independent group for distinct models", ErrInvalidBatch, job.Key)
		}
		if _, exists := byKey[job.Key]; exists {
			return fmt.Errorf("%w: duplicate job key %q", ErrInvalidBatch, job.Key)
		}
		byKey[job.Key] = i
		if job.Frozen != nil {
			if job.Frozen.Name != job.Definition {
				return fmt.Errorf("%w: job %q frozen definition does not match selected definition", ErrInvalidBatch, job.Key)
			}
			if err := validateDefinition(*job.Frozen); err != nil {
				return fmt.Errorf("%w: job %q: %v", ErrInvalidBatch, job.Key, err)
			}
			if utf8.RuneCountInString(job.Frozen.Instruction) > maxDefinitionInstructionRunes || utf8.RuneCountInString(job.Frozen.Output) > maxDefinitionOutputRunes {
				return fmt.Errorf("%w: definition for job %q exceeds its prompt limit", ErrInvalidBatch, job.Key)
			}
		}
		promptRunes := utf8.RuneCountInString(job.Goal) + utf8.RuneCountInString(job.Acceptance)
		artifactInputs := make(map[[2]string]bool)
		if job.Frozen != nil {
			promptRunes += utf8.RuneCountInString(job.Frozen.Instruction) + utf8.RuneCountInString(job.Frozen.Output)
		}
		for inputIndex, input := range job.Inputs {
			promptRunes += utf8.RuneCountInString(input.Text)
			switch input.Kind {
			case InputMaterial, InputAttachment:
				if input.ID == "" {
					return fmt.Errorf("%w: job %q input %d requires an id", ErrInvalidBatch, job.Key, inputIndex)
				}
			case InputText:
				if strings.TrimSpace(input.Text) == "" {
					return fmt.Errorf("%w: job %q input %d requires text", ErrInvalidBatch, job.Key, inputIndex)
				}
				if utf8.RuneCountInString(input.Text) > maxJobTextRunes {
					return fmt.Errorf("%w: job %q input %d exceeds the text limit", ErrInvalidBatch, job.Key, inputIndex)
				}
			case InputResult:
				if input.ID == "" {
					return fmt.Errorf("%w: job %q result input %d requires an id", ErrInvalidBatch, job.Key, inputIndex)
				}
			case InputArtifact:
				if strings.TrimSpace(input.ID) == "" || strings.TrimSpace(input.Name) == "" || strings.TrimSpace(input.Name) != input.Name {
					return fmt.Errorf("%w: job %q artifact input %d requires a producer key and file name", ErrInvalidBatch, job.Key, inputIndex)
				}
				artifactKey := [2]string{input.ID, input.Name}
				if artifactInputs[artifactKey] {
					return fmt.Errorf("%w: job %q repeats artifact %q from producer %q", ErrInvalidBatch, job.Key, input.Name, input.ID)
				}
				artifactInputs[artifactKey] = true
				if job.Frozen == nil || strings.TrimSpace(job.Frozen.Image) == "" {
					return fmt.Errorf("%w: job %q artifact input %d requires a frozen sandbox image", ErrInvalidBatch, job.Key, inputIndex)
				}
			default:
				return fmt.Errorf("%w: job %q input %d has unknown kind %q", ErrInvalidBatch, job.Key, inputIndex, input.Kind)
			}
		}
		if promptRunes > maxJobPromptRunes {
			return fmt.Errorf("%w: job %q prompt exceeds %d Unicode code points", ErrInvalidBatch, job.Key, maxJobPromptRunes)
		}
	}

	// Edges point from prerequisites to dependent jobs.
	adjacency := make([][]int, len(jobs))
	indegree := make([]int, len(jobs))
	edges := make(map[[2]int]struct{})
	addEdge := func(from, to int) {
		key := [2]int{from, to}
		if _, exists := edges[key]; exists {
			return
		}
		edges[key] = struct{}{}
		adjacency[from] = append(adjacency[from], to)
		indegree[to]++
	}
	for i, job := range jobs {
		for _, dependency := range job.DependsOn {
			from, ok := byKey[dependency]
			if !ok {
				return fmt.Errorf("%w: job %q depends on unknown job %q", ErrInvalidBatch, job.Key, dependency)
			}
			addEdge(from, i)
		}
		for _, input := range job.Inputs {
			if input.Kind != InputResult && input.Kind != InputArtifact {
				continue
			}
			if from, ok := byKey[input.ID]; ok {
				if input.Kind == InputArtifact {
					producer := jobs[from]
					if producer.Frozen == nil || strings.TrimSpace(producer.Frozen.Image) == "" {
						return fmt.Errorf("%w: artifact producer %q requires a frozen sandbox image", ErrInvalidBatch, producer.Key)
					}
				}
				addEdge(from, i)
			} else if input.Kind == InputArtifact {
				return fmt.Errorf("%w: job %q artifact input references unknown same-batch producer %q", ErrInvalidBatch, job.Key, input.ID)
			}
		}
	}

	queue := make([]int, 0, len(jobs))
	for i, degree := range indegree {
		if degree == 0 {
			queue = append(queue, i)
		}
	}
	visited := 0
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		visited++
		for _, dependent := range adjacency[next] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				queue = append(queue, dependent)
			}
		}
	}
	if visited != len(jobs) {
		return fmt.Errorf("%w: dependency cycle", ErrInvalidBatch)
	}

	if err := validateIndependentGroups(jobs, adjacency); err != nil {
		return err
	}
	return nil
}

func validateIndependentGroups(jobs []Job, adjacency [][]int) error {
	groups := make(map[string][]int)
	for i, job := range jobs {
		if job.IndependentGroup != "" {
			groups[job.IndependentGroup] = append(groups[job.IndependentGroup], i)
		}
	}
	for group, members := range groups {
		requireDifferentModels := false
		for _, member := range members {
			requireDifferentModels = requireDifferentModels || jobs[member].RequireDifferentModels
		}
		if requireDifferentModels {
			if len(members) < 2 {
				return fmt.Errorf("%w: independent group %q requires at least two jobs", ErrInvalidBatch, group)
			}
			models := make(map[string]string, len(members))
			for _, member := range members {
				job := jobs[member]
				if job.Frozen == nil || strings.TrimSpace(job.Frozen.ModelName) == "" {
					return fmt.Errorf("%w: independent group %q requires frozen model names", ErrInvalidBatch, group)
				}
				if other, exists := models[job.Frozen.ModelName]; exists {
					return fmt.Errorf("%w: independent jobs %q and %q use the same model %q", ErrInvalidBatch, other, job.Key, job.Frozen.ModelName)
				}
				models[job.Frozen.ModelName] = job.Key
			}
		}

		memberSet := make(map[int]bool, len(members))
		for _, member := range members {
			memberSet[member] = true
		}
		for _, start := range members {
			seen := make(map[int]bool)
			stack := append([]int(nil), adjacency[start]...)
			for len(stack) > 0 {
				next := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if seen[next] {
					continue
				}
				seen[next] = true
				if memberSet[next] {
					return fmt.Errorf("%w: independent group %q has a dependency path between %q and %q", ErrInvalidBatch, group, jobs[start].Key, jobs[next].Key)
				}
				stack = append(stack, adjacency[next]...)
			}
		}
	}
	return nil
}

func validateDefinition(definition Definition) error {
	if strings.TrimSpace(definition.Name) == "" || strings.TrimSpace(definition.Executor) == "" {
		return errors.New("definition requires name and executor")
	}
	if utf8.RuneCountInString(definition.Instruction) > maxDefinitionInstructionRunes || utf8.RuneCountInString(definition.Output) > maxDefinitionOutputRunes {
		return errors.New("definition instruction or output exceeds its prompt limit")
	}
	return nil
}

func freezeDefinition(definition Definition) Definition {
	definition.Tools = append([]string(nil), definition.Tools...)
	if definition.Version == "" {
		unsigned := definition
		unsigned.Version = ""
		encoded, _ := json.Marshal(unsigned)
		sum := sha256.Sum256(encoded)
		definition.Version = hex.EncodeToString(sum[:])
	}
	return definition
}

func cloneJobs(jobs []Job) []Job {
	cloned := make([]Job, len(jobs))
	for i, job := range jobs {
		cloned[i] = job
		cloned[i].Inputs = append([]Input(nil), job.Inputs...)
		cloned[i].DependsOn = append([]string(nil), job.DependsOn...)
		if job.Frozen != nil {
			definition := freezeDefinition(*job.Frozen)
			cloned[i].Frozen = &definition
		}
	}
	return cloned
}

func (spec JobSpec) Job() Job { return toJob(spec) }

func toJob(spec JobSpec) Job {
	return Job{
		Key:                    spec.Key,
		Definition:             spec.Definition,
		Goal:                   spec.Goal,
		Acceptance:             spec.Acceptance,
		Inputs:                 append([]Input(nil), spec.Inputs...),
		DependsOn:              append([]string(nil), spec.DependsOn...),
		IndependentGroup:       spec.IndependentGroup,
		RequireDifferentModels: spec.RequireDifferentModels,
		Replaces:               cloneOrigin(spec.Replaces),
	}
}

func sameJobSpec(a, b Job) bool {
	if a.Key != b.Key || a.Definition != b.Definition || a.Goal != b.Goal || a.Acceptance != b.Acceptance || a.IndependentGroup != b.IndependentGroup || a.RequireDifferentModels != b.RequireDifferentModels || !sameOrigin(a.Replaces, b.Replaces) || len(a.Inputs) != len(b.Inputs) || len(a.DependsOn) != len(b.DependsOn) {
		return false
	}
	for i := range a.Inputs {
		if a.Inputs[i] != b.Inputs[i] {
			return false
		}
	}
	for i := range a.DependsOn {
		if a.DependsOn[i] != b.DependsOn[i] {
			return false
		}
	}
	return true
}

func cloneOrigin(origin *JobOrigin) *JobOrigin {
	if origin == nil {
		return nil
	}
	copyOrigin := *origin
	return &copyOrigin
}

func sameOrigin(a, b *JobOrigin) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.BatchID == b.BatchID && a.JobKey == b.JobKey
}
