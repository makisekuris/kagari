package subagent

import (
	"strings"
	"testing"
)

func TestFreezeJobsBindsCopyAndVersion(t *testing.T) {
	definition := testDefinition("general", "general", "text-v1")
	definition.Tools = []string{"read", "search"}
	jobs, err := FreezeJobs([]Definition{definition}, []Job{testJob("extract")})
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].Frozen == nil || jobs[0].Frozen.Version == "" {
		t.Fatalf("definition was not frozen: %+v", jobs[0].Frozen)
	}
	definition.Tools[0] = "write"
	if jobs[0].Frozen.Tools[0] != "read" {
		t.Fatalf("frozen definition shares mutable tools slice: %+v", jobs[0].Frozen.Tools)
	}
}

func TestValidateJobsRejectsSelfCyclesAndBlindTransitiveLeak(t *testing.T) {
	self := testJob("self")
	self.DependsOn = []string{"self"}
	if err := ValidateJobs([]Job{self}); err == nil {
		t.Fatal("self dependency passed validation")
	}

	self = testJob("self")
	self.Inputs = []Input{{Kind: InputResult, ID: "self"}}
	if err := ValidateJobs([]Job{self}); err == nil {
		t.Fatal("self result input passed validation")
	}

	first := testJob("review-a")
	first.IndependentGroup = "blind"
	bridge := testJob("bridge")
	bridge.DependsOn = []string{first.Key}
	last := testJob("review-b")
	last.IndependentGroup = first.IndependentGroup
	last.DependsOn = []string{bridge.Key}
	jobs, err := FreezeJobs([]Definition{testDefinition("general", "general", "text-v1")}, []Job{first, bridge, last})
	if err == nil {
		t.Fatalf("transitive peer path passed validation: %+v", jobs)
	}
}

func TestValidateJobsRequiresDistinctActualModels(t *testing.T) {
	first := testJob("model-a")
	first.Definition = "reviewer-a"
	first.IndependentGroup = "double-check"
	first.RequireDifferentModels = true
	second := testJob("model-b")
	second.Definition = "reviewer-b"
	second.IndependentGroup = first.IndependentGroup
	second.RequireDifferentModels = true

	if err := ValidateJobs([]Job{first, second}); err == nil {
		t.Fatal("distinct-model requirement without group definitions passed")
	}

	firstDefinition := testDefinition("reviewer-a", "general", "model-name")
	firstDefinition.Model = "alias-one"
	secondDefinition := testDefinition("reviewer-b", "general", "model-name")
	secondDefinition.Model = "alias-two"
	if _, err := FreezeJobs([]Definition{firstDefinition, secondDefinition}, []Job{first, second}); err == nil {
		t.Fatal("different aliases to the same configured model passed as distinct")
	}

	secondDefinition.ModelName = "another-model"
	secondDefinition.ModelIdentity = "identity-another-model"
	if _, err := FreezeJobs([]Definition{firstDefinition, secondDefinition}, []Job{first, second}); err != nil {
		t.Fatal(err)
	}

	ungrouped := testJob("ungrouped")
	ungrouped.Definition = "reviewer-a"
	ungrouped.RequireDifferentModels = true
	if err := ValidateJobs([]Job{ungrouped}); err == nil {
		t.Fatal("distinct-model requirement without an independent group passed")
	}
}

func TestValidateJobsRejectsMalformedAndOversizedText(t *testing.T) {
	job := testJob("  ")
	if err := ValidateJobs([]Job{job}); err == nil {
		t.Fatal("blank key passed validation")
	}
	job = testJob("text")
	job.Inputs = []Input{{Kind: InputText, Text: strings.Repeat("界", maxJobTextRunes+1)}}
	if err := ValidateJobs([]Job{job}); err == nil {
		t.Fatal("oversized explicit input passed validation")
	}
	job = testJob("text")
	job.Inputs = []Input{{Kind: InputText, Text: "   "}}
	if err := ValidateJobs([]Job{job}); err == nil {
		t.Fatal("blank explicit input passed validation")
	}
}
