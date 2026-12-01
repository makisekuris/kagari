package subagent

import "unicode/utf8"

func clipRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	end := 0
	for i := 0; i < limit; i++ {
		_, size := utf8.DecodeRuneInString(value[end:])
		end += size
	}
	return value[:end] + "…"
}

func boundedEvidence(items []Evidence, limit, runeLimit int) ([]Evidence, int) {
	if len(items) <= limit {
		limit = len(items)
	}
	out := make([]Evidence, limit)
	for i := 0; i < limit; i++ {
		out[i] = items[i]
		out[i].Kind = clipRunes(out[i].Kind, runeLimit)
		out[i].ID = clipRunes(out[i].ID, runeLimit)
		out[i].Version = clipRunes(out[i].Version, runeLimit)
		out[i].Quote = clipRunes(out[i].Quote, runeLimit)
	}
	return out, len(items) - limit
}

func boundedStrings(items []string, limit, runeLimit int) ([]string, int) {
	if len(items) <= limit {
		limit = len(items)
	}
	out := make([]string, limit)
	for i := 0; i < limit; i++ {
		out[i] = clipRunes(items[i], runeLimit)
	}
	return out, len(items) - limit
}

func boundedReview(review ReviewRecord) ReviewRecord {
	review = cloneReview(review)
	review.Decision.Checked = clipRunes(review.Decision.Checked, 300)
	review.Decision.Basis = clipRunes(review.Decision.Basis, 300)
	review.Decision.RetryInstruction = clipRunes(review.Decision.RetryInstruction, 300)
	review.Decision.Gaps, _ = boundedStrings(review.Decision.Gaps, 3, 200)
	return review
}
