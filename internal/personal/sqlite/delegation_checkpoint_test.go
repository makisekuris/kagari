package sqlite

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

func TestLargeDelegationArchiveStaysOutOfContinuationCheckpoint(t *testing.T) {
	archive := &subagent.Archive{Batches: []subagent.BatchArchive{{Jobs: []subagent.JobArchive{{Job: subagent.Job{Key: "table"}, Outcome: &subagent.Outcome{Body: strings.Repeat("原文\n", personal.MaxTaskChars)}}}}}}
	result := personal.StageResult{Delegations: archive, Summary: "详表已核验。"}
	checkpoint := stageCheckpoint(17, result)
	if utf8.RuneCountInString(checkpoint) > personal.MaxTaskChars || strings.Contains(checkpoint, "原文") || !strings.Contains(checkpoint, "详表已核验") {
		t.Fatal("checkpoint lost its summary or embedded a full archive")
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	run := personal.Run{ID: 17, Result: string(data)}
	card := personal.SummarizeRunResult(run)
	if len(card.Jobs) != 1 || card.Jobs[0].Key != "table" || !strings.Contains(card.ReadRun, "17") {
		t.Fatalf("missing callback references: %+v", card)
	}
	if strings.Contains(personal.RunCard(run).Result, "原文") {
		t.Fatal("get_run returned the full archive")
	}
}
