package personal

import (
	"strings"
	"testing"
)

func TestDecodeTaskInputKeepsLegacyTasksWithoutFileDelivery(t *testing.T) {
	input, err := DecodeTaskInput(`{"goal":"Read the supplied file","context":"Existing task input"}`)
	if err != nil || input.FileDelivery != nil {
		t.Fatalf("legacy task input=%+v, error=%v", input, err)
	}
}

func TestDecodeTaskInputValidatesFileDeliveryPlan(t *testing.T) {
	valid, err := DecodeTaskInput(`{"goal":"Prepare files","file_delivery":{"shared_input":{"job":"normalize","name":"source.csv"},"files":[{"job":"report","name":"summary.pdf"}]}}`)
	if err != nil || valid.FileDelivery == nil || valid.FileDelivery.SharedInput == nil || valid.FileDelivery.Files[0].Job != "report" {
		t.Fatalf("valid task input=%+v, error=%v", valid, err)
	}
	for _, raw := range []string{
		`{"goal":"Prepare files","file_delivery":{"files":[]}}`,
		`{"goal":"Prepare files","file_delivery":{"files":[{"job":"report","name":"../summary.pdf"}]}}`,
	} {
		if _, err := DecodeTaskInput(raw); err == nil || !strings.Contains(err.Error(), "file delivery") && !strings.Contains(err.Error(), "filename") {
			t.Errorf("DecodeTaskInput(%s) error=%v, want invalid plan", raw, err)
		}
	}
}
