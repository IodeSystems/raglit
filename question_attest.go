package raglit

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/iodesystems/raglit/attest"
)

// Attesting answered questions (F7).
//
// A question fragment is a machine claim, like an identity summary: the
// document's own fragments answer it, a model phrased the question, and a
// person must be able to rule on the question+answer pair without mistaking
// it for the document's words. This file is the attest producer for that
// claim. It changes no attest behaviour: a question+answer pair is an
// ordinary attest.Unit, sealed by the ordinary Reading.Seal, and judged by
// the ordinary verdict kinds (confirmed, corrected, affirmed, unsupported,
// unclear, retract).
//
// The load-bearing property is the unit id. UnitID digests the locator,
// label, text and evidence, and this producer puts the question in both the
// locator and the label and the answer in both the locator and the text, so
// the id is a content hash of question+answer (plus its references). A
// regenerated answer — or a regenerated question — is therefore a different
// unit, and attest.Resolve reports verdicts recorded against the old unit as
// Orphaned instead of carrying them onto a claim nobody ruled on. An
// unchanged question+answer seals to the same id and keeps its verdicts.
// Refs are part of Evidence, not Extra, for the same reason: a verdict was
// given against a particular passage, and moving the passage is a different
// claim. Extra still carries the refs in readable form for consumers; Extra
// is deliberately not digested, but Evidence already covers the orphaning.

// QuestionProducer identifies readings sealed by this producer.
const QuestionProducer = "raglit/questions"

// QuestionRef is one passage a question's answer comes from: the fragment's
// page and order, and an optional short quoted span a reviewer can check
// against the page. This mirrors the refs stored on origin='question'
// fragments; it is kept here, rather than imported from the search surface,
// so sealing a reading does not depend on the store's hit shape.
type QuestionRef struct {
	Page  int    `json:"page"`
	Ord   int    `json:"ord"`
	Quote string `json:"quote,omitempty"`
}

// AnsweredQuestion is one machine-generated question and the answer the
// document's fragments support for it. Both are required: a question with
// no answer is an aspiration, not a claim, and an answer with no question
// is not attested as a question.
type AnsweredQuestion struct {
	Question string
	Answer   string
	Refs     []QuestionRef
}

// QuestionReading seals questions into an attest reading for asset.
//
// The reading's units are in the order given. A duplicate question+answer
// pair is an error rather than a second unit: two identical claims seal to
// one id, and attest.Resolve refuses a reading containing an id twice.
// Empty questions, empty answers and negative coordinates are errors for
// the same reason a blank claim is not a claim.
func QuestionReading(asset attest.Asset, producer string, questions []AnsweredQuestion) (*attest.Reading, error) {
	if asset.ID == "" {
		return nil, fmt.Errorf("raglit: question reading: asset has no id")
	}
	if len(questions) == 0 {
		return nil, fmt.Errorf("raglit: question reading: no questions for %q", asset.ID)
	}
	if producer == "" {
		producer = QuestionProducer
	}
	seen := make(map[string]struct{}, len(questions))
	units := make([]attest.Unit, 0, len(questions))
	for i, q := range questions {
		question := strings.TrimSpace(q.Question)
		answer := strings.TrimSpace(q.Answer)
		if question == "" {
			return nil, fmt.Errorf("raglit: question reading: question %d has no question", i)
		}
		if answer == "" {
			return nil, fmt.Errorf("raglit: question reading: question %d (%q) has no answer", i, question)
		}
		key := question + "\x00" + answer
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("raglit: question reading: question %q with the same answer appears twice", question)
		}
		seen[key] = struct{}{}
		refs := make([]QuestionRef, len(q.Refs))
		for j, r := range q.Refs {
			if r.Page < 0 || r.Ord < 0 {
				return nil, fmt.Errorf("raglit: question reading: question %d ref %d has negative page/ord (%d,%d)", i, j, r.Page, r.Ord)
			}
			refs[j] = QuestionRef{Page: r.Page, Ord: r.Ord, Quote: strings.TrimSpace(r.Quote)}
		}
		evidence, err := json.Marshal(refs)
		if err != nil {
			return nil, fmt.Errorf("raglit: question reading: encoding refs for %q: %w", question, err)
		}
		extra, err := json.Marshal(struct {
			Refs []QuestionRef `json:"refs"`
		}{Refs: refs})
		if err != nil {
			return nil, fmt.Errorf("raglit: question reading: encoding refs for %q: %w", question, err)
		}
		units = append(units, attest.Unit{
			Locator: attest.Locator{Binding: &attest.Binding{Sentence: question, Claim: answer}},
			Text:    answer,
			Label:   question,
			// Evidence is the exact references the claim was read from.
			// Keeping it in the digest is what makes a moved reference
			// orphan old verdicts, as a changed crop does for regions.
			Evidence: string(evidence),
			Extra:    extra,
		})
	}
	r := &attest.Reading{Asset: asset, Producer: producer, Units: units}
	if err := r.Seal(); err != nil {
		return nil, fmt.Errorf("raglit: question reading: %w", err)
	}
	return r, nil
}

// QuestionReadingForDoc seals the document's current questions into an
// attest reading, naming the document as the asset. The questions are
// supplied by the caller — the generation pass that just produced them —
// rather than re-read from indexed fragments, so this producer never
// re-derives a question from a previous summary or from its own fragment
// text. The store only establishes that the document exists and supplies
// its title; the caller's questions are the claim.
func (s *Store) QuestionReadingForDoc(path string, questions []AnsweredQuestion) (*attest.Reading, error) {
	var title string
	err := s.db.QueryRow(`SELECT title FROM documents WHERE path = ?`, path).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("raglit: no document with path %q", path)
	}
	if err != nil {
		return nil, err
	}
	return QuestionReading(attest.Asset{ID: path, Name: title, Kind: attest.KindText}, QuestionProducer, questions)
}
