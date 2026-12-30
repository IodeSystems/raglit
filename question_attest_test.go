package raglit

import (
	"encoding/json"
	"testing"

	"github.com/iodesystems/raglit/attest"
)

func questionAsset() attest.Asset {
	return attest.Asset{ID: "doc.md", Name: "Doc", Kind: attest.KindText}
}

func firstQuestion() AnsweredQuestion {
	return AnsweredQuestion{
		Question: "What did the parties agree about escrow?",
		Answer:   "Escrow of $10,000 until delivery.",
		Refs:     []QuestionRef{{Page: 3, Ord: 2, Quote: "escrow of $10,000 until delivery"}},
	}
}

// The spec, as a composition: a verdict recorded against a sealed
// question+answer unit survives a re-seal of the same pair, and is orphaned
// — not carried forward — when the regenerated answer changes the unit id.
func TestQuestionReadingOrphansVerdictsOnChange(t *testing.T) {
	v1, err := QuestionReading(questionAsset(), "", []AnsweredQuestion{firstQuestion()})
	if err != nil {
		t.Fatal(err)
	}
	if len(v1.Units) != 1 {
		t.Fatalf("got %d units, want 1", len(v1.Units))
	}
	oldID := v1.Units[0].ID
	verdict := attest.Entry{Kind: attest.Confirmed, Unit: oldID, By: "carl"}

	// Unchanged: same question+answer seals to the same id, verdict applies.
	again, err := QuestionReading(questionAsset(), "", []AnsweredQuestion{firstQuestion()})
	if err != nil {
		t.Fatal(err)
	}
	if again.Units[0].ID != oldID {
		t.Fatalf("unchanged question+answer resealed to %q, want %q", again.Units[0].ID, oldID)
	}
	st, err := attest.Resolve(again, []attest.Entry{verdict})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Orphaned) != 0 || st.Stats.Confirmed != 1 || st.Stats.Untouched != 0 {
		t.Fatalf("unchanged reading lost its verdict: orphaned=%+v stats=%+v", st.Orphaned, st.Stats)
	}

	// Changed answer: new id, old verdict orphaned, new unit untouched.
	changed := firstQuestion()
	changed.Answer = "Escrow of $20,000 until delivery."
	v2, err := QuestionReading(questionAsset(), "", []AnsweredQuestion{changed})
	if err != nil {
		t.Fatal(err)
	}
	if v2.Units[0].ID == oldID {
		t.Fatalf("changed answer kept unit id %q — verdict would attach to a claim nobody ruled on", oldID)
	}
	st, err = attest.Resolve(v2, []attest.Entry{verdict})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Orphaned) != 1 || st.Orphaned[0].Unit != oldID {
		t.Fatalf("changed answer did not orphan the old verdict: %+v", st.Orphaned)
	}
	if st.Stats.Confirmed != 0 || st.Stats.Untouched != 1 {
		t.Fatalf("orphaned verdict counted against the new unit: %+v", st.Stats)
	}

	// Changed question alone orphans too: the id hashes question+answer.
	reworded := firstQuestion()
	reworded.Question = "How much escrow did the parties agree on?"
	v3, err := QuestionReading(questionAsset(), "", []AnsweredQuestion{reworded})
	if err != nil {
		t.Fatal(err)
	}
	if v3.Units[0].ID == oldID {
		t.Fatal("changed question kept unit id")
	}
	if st, err := attest.Resolve(v3, []attest.Entry{verdict}); err != nil || len(st.Orphaned) != 1 {
		t.Fatalf("changed question did not orphan: err=%v orphaned=%+v", err, st.Orphaned)
	}
}

func TestQuestionReadingCarriesQuestionAnswerAndRefs(t *testing.T) {
	r, err := QuestionReading(questionAsset(), "raglit/questions", []AnsweredQuestion{firstQuestion()})
	if err != nil {
		t.Fatal(err)
	}
	u := r.Units[0]
	if u.Text != firstQuestion().Answer || u.Label != firstQuestion().Question {
		t.Errorf("unit text/label = %q/%q, want answer/question", u.Text, u.Label)
	}
	if u.Locator.Binding == nil || u.Locator.Binding.Sentence != firstQuestion().Question || u.Locator.Binding.Claim != firstQuestion().Answer {
		t.Errorf("binding locator = %+v, want question/answer", u.Locator.Binding)
	}
	var extra struct {
		Refs []QuestionRef `json:"refs"`
	}
	if err := json.Unmarshal(u.Extra, &extra); err != nil || len(extra.Refs) != 1 || extra.Refs[0] != firstQuestion().Refs[0] {
		t.Errorf("extra refs = %+v err=%v, want %v", extra.Refs, err, firstQuestion().Refs)
	}
	// A moved reference is a different claim: it orphans like a new crop.
	moved := firstQuestion()
	moved.Refs = []QuestionRef{{Page: 4, Ord: 0, Quote: "escrow of $10,000 until delivery"}}
	r2, err := QuestionReading(questionAsset(), "", []AnsweredQuestion{moved})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Units[0].ID == u.ID {
		t.Error("changed ref kept unit id")
	}
}

func TestQuestionReadingRejectsUnattestableQuestions(t *testing.T) {
	for name, qs := range map[string][]AnsweredQuestion{
		"none":        {},
		"no question": {{Answer: "x"}},
		"no answer":   {{Question: "Q?"}},
		"duplicate":   {firstQuestion(), firstQuestion()},
		"bad ref":     {{Question: "Q?", Answer: "A", Refs: []QuestionRef{{Page: -1}}}},
	} {
		if _, err := QuestionReading(questionAsset(), "", qs); err == nil {
			t.Errorf("%s: got no error, want one", name)
		}
	}
}

func TestQuestionReadingForDoc(t *testing.T) {
	s := testStore(t)
	if _, err := s.QuestionReadingForDoc("missing.md", []AnsweredQuestion{firstQuestion()}); err == nil {
		t.Fatal("missing document: got no error")
	}
	if err := s.Ingest(t.Context(), Document{Path: "doc.md", Title: "Doc", Fragments: []Fragment{{Page: 1, Ord: 0, Text: "body"}}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.QuestionReadingForDoc("doc.md", []AnsweredQuestion{firstQuestion()})
	if err != nil {
		t.Fatal(err)
	}
	if r.Asset.ID != "doc.md" || r.Asset.Name != "Doc" || r.Producer != QuestionProducer || len(r.Units) != 1 {
		t.Fatalf("reading = %+v units=%d", r.Asset, len(r.Units))
	}
}
