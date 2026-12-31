package raglit

import (
	"path/filepath"
	"strings"
	"testing"
)

func tmpJudgements(t *testing.T) *JudgementStore {
	t.Helper()
	js, err := OpenJudgements(filepath.Join(t.TempDir(), "raglit-audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { js.Close() })
	return js
}

// A pair is ONE fact. Ruled from either direction it is the same ruling, or the
// corpus ends up holding "A is a copy of B" and "B is unrelated to A" at once.
func TestAPairIsOneFactWhicheverWayItIsGiven(t *testing.T) {
	js := tmpJudgements(t)
	if err := js.PutRelation(Mark{A: "z.pdf", B: "a.pdf", Kind: MarkCopy}); err != nil {
		t.Fatal(err)
	}
	for _, order := range [][2]string{{"z.pdf", "a.pdf"}, {"a.pdf", "z.pdf"}} {
		m, ok, err := js.Relation(order[0], order[1])
		if err != nil || !ok {
			t.Fatalf("%v: not found (%v)", order, err)
		}
		if m.Kind != MarkCopy {
			t.Errorf("%v: got %q", order, m.Kind)
		}
	}
	all, err := js.Relations()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("one ruling became %d — the UNIQUE(a,b) constraint is what prevents that", len(all))
	}
	if all[0].A != "a.pdf" {
		t.Errorf("sides not normalized: %+v", all[0])
	}
}

// Rulings must outlive the process that made them, and a correction is a new
// line rather than an edit — the earlier belief stays readable.
// A correction must replace the live answer AND leave the earlier belief
// readable. The append-only file gave the second property for free; a table has
// to keep it on purpose, which is what judgement_log is for.
func TestACorrectionReplacesTheAnswerAndKeepsTheHistory(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "raglit-audit.jsonl")
	js, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	if err := js.PutRelation(Mark{A: "a.pdf", B: "b.pdf", Kind: MarkCopy, Note: "first look"}); err != nil {
		t.Fatal(err)
	}
	if err := js.PutRelation(Mark{A: "a.pdf", B: "b.pdf", Kind: MarkVersion, Supersedes: "b.pdf", Note: "AF# differs"}); err != nil {
		t.Fatal(err)
	}
	js.Close()

	back, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	m, ok, err := back.Relation("a.pdf", "b.pdf")
	if err != nil || !ok {
		t.Fatalf("ruling did not survive a reopen (%v)", err)
	}
	if m.Kind != MarkVersion || m.Supersedes != "b.pdf" {
		t.Errorf("the correction did not win: %+v", m)
	}
	hist, err := back.History("relation", "a.pdf\x00b.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("want both rulings in the history, got %d", len(hist))
	}
	if hist[0].Relation == nil || !strings.Contains(hist[0].Relation.Note, "first look") {
		t.Error("the superseded ruling was erased instead of kept")
	}
}

func TestAFreshDatabaseIsAnUnruledCorpusNotAnError(t *testing.T) {
	js := tmpJudgements(t)
	all, err := js.Relations()
	if err != nil {
		t.Fatalf("a corpus nobody has ruled on is not an error: %v", err)
	}
	if len(all) != 0 {
		t.Error("invented rulings from nothing")
	}
}

// Supersedes names a SIDE. A value that is not one of the pair is a typo that
// would otherwise be stored and read later as an ordering.
func TestSupersedesIsValidated(t *testing.T) {
	r := tmpJudgements(t)
	if err := r.PutRelation(Mark{A: "a.pdf", B: "b.pdf", Kind: MarkVersion, Supersedes: "c.pdf"}); err == nil {
		t.Error("accepted a superseding side that is not in the pair")
	}
	if err := r.PutRelation(Mark{A: "a.pdf", B: "b.pdf", Kind: MarkCopy, Supersedes: "a.pdf"}); err == nil {
		t.Error("accepted an ordering on a copy, which has no ordering")
	}
	if err := r.PutRelation(Mark{A: "a.pdf", B: "a.pdf", Kind: MarkCopy}); err == nil {
		t.Error("accepted a document as a copy of itself")
	}
	if err := r.PutRelation(Mark{A: "a.pdf", B: "b.pdf", Kind: "probably"}); err == nil {
		t.Error("accepted an unknown kind")
	}
}

// ── the proposal rule ──────────────────────────────────────────────────

// The case the feature exists for: a re-recorded instrument. High coverage AND a
// number that was substituted, not dropped.
func TestProposesVersionOnPairedNumericSubstitution(t *testing.T) {
	p := Propose(DocMatch{
		Relation:           RelDuplicate,
		Jaccard:            0.95,
		NumericOnlyInProbe: []string{"9404150061"},
		NumericOnlyInMatch: []string{"201503110042"},
	})
	if p.Kind != MarkVersion {
		t.Fatalf("want version, got %q — %s", p.Kind, p.Why)
	}
	if !strings.Contains(p.Why, "9404150061") || !strings.Contains(p.Why, "201503110042") {
		t.Errorf("the why must name what differs: %s", p.Why)
	}
}

// A date substitution is the clearest possible refiling signal and says so.
func TestProposesVersionAndSaysDateWhenADateMoved(t *testing.T) {
	p := Propose(DocMatch{
		Relation:           RelDuplicate,
		NumericOnlyInProbe: []string{"1993"},
		NumericOnlyInMatch: []string{"2008"},
	})
	if p.Kind != MarkVersion {
		t.Fatalf("want version, got %q", p.Kind)
	}
	if !strings.Contains(p.Why, "date") {
		t.Errorf("a moved date should be named as such: %s", p.Why)
	}
}

// The garbled-OCR case — the 2008 lot certification reading "LAURENCE MOONION".
// Nothing was refiled; a scan was read badly. One-sided numeric loss must NOT
// become a version, but it must not be silently confident either.
func TestOneSidedNumericLossIsACopyButNotConfident(t *testing.T) {
	p := Propose(DocMatch{
		Relation:           RelDuplicate,
		Jaccard:            0.95,
		NumericOnlyInProbe: []string{"25.00", "9404150061"},
	})
	if p.Kind != MarkCopy {
		t.Fatalf("want copy, got %q — %s", p.Kind, p.Why)
	}
	if p.Confident {
		t.Error("a one-sided numeric difference is exactly where a real deletion hides — must not be confident")
	}
	if !strings.Contains(p.Why, "25.00") {
		t.Errorf("the missing numbers must be named so they can be checked: %s", p.Why)
	}
}

func TestIdenticalIsAConfidentCopy(t *testing.T) {
	p := Propose(DocMatch{Relation: RelIdentical})
	if p.Kind != MarkCopy || !p.Confident {
		t.Errorf("identical text is a copy and needs no reading: %+v", p)
	}
}

// Containment is still the same instrument — a deed inside a title commitment —
// so it is proposable, and the direction is stated because it decides which
// document is the better evidence.
func TestContainmentIsProposableAndNamesTheDirection(t *testing.T) {
	p := Propose(DocMatch{Relation: RelProbeInside})
	if p.Kind != MarkCopy {
		t.Fatalf("want copy, got %q", p.Kind)
	}
	if !strings.Contains(p.Why, "inside") {
		t.Errorf("direction must be stated: %s", p.Why)
	}
}

// A bare overlap means shared county forms or a quotation. Proposing anything
// there is a claim about meaning the numbers do not support, so it stays open.
func TestOverlapStaysOpenRatherThanGuessing(t *testing.T) {
	p := Propose(DocMatch{Relation: RelOverlap, MatchedChars: 900})
	if p.Kind != "" {
		t.Errorf("overlap should not be classified, got %q", p.Kind)
	}
	if p.Why == "" {
		t.Error("an open pair still owes the reader a reason")
	}
}

// ── directional kinds ──────────────────────────────────────────────────

// sp: corrected-by keeps its direction.
//
// The pair is NOT sorted into a canonical order, the store keeps the sides as
// recorded, and the corrected document is returned — present, not hidden. This
// is the composition test: it records in one direction, reads it back in both,
// and checks that no normalization happened anywhere on the way.
func TestCorrectedByKeepsDirection(t *testing.T) {
	js := tmpJudgements(t)
	// Record as given: 2008 is corrected by 2022. A is the corrected one.
	const earlier, later = "2008-survey.pdf", "2022-survey.pdf"
	if err := js.PutRelation(Mark{
		A: earlier, B: later, Kind: MarkCorrectedBy,
		Note: "shed location wrong", By: "carl",
	}); err != nil {
		t.Fatal(err)
	}

	// Read back in the recorded order: sides must come out exactly as given.
	m, ok, err := js.Relation(earlier, later)
	if err != nil || !ok {
		t.Fatalf("not found in recorded order: %v", err)
	}
	if m.A != earlier || m.B != later {
		t.Fatalf("direction lost: got A=%q B=%q, want A=%q B=%q", m.A, m.B, earlier, later)
	}

	// And in the REVERSED order: still found, and the direction is preserved —
	// not flipped to match the order it was asked in.
	m2, ok, err := js.Relation(later, earlier)
	if err != nil || !ok {
		t.Fatalf("not found in reversed order: %v", err)
	}
	if m2.A != earlier || m2.B != later {
		t.Fatalf("reversed query flipped the direction: got A=%q B=%q", m2.A, m2.B)
	}

	// The full list holds exactly one ruling, with the original sides.
	all, err := js.Relations()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("one directional ruling became %d: %+v", len(all), all)
	}
	if all[0].A != earlier || all[0].B != later || all[0].Kind != MarkCorrectedBy {
		t.Errorf("ruling changed in the list: %+v", all[0])
	}

	// The corrected document is NOT hidden: it answers for itself.
	rels, err := js.RelationsFor(earlier)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 {
		t.Fatalf("the corrected document is missing from its own relations: %+v", rels)
	}
	dir, err := js.DirectionalRelationsFor(earlier)
	if err != nil {
		t.Fatal(err)
	}
	if len(dir) != 1 || !dir[0].DocIsA {
		t.Errorf("corrected document must show as the corrected side (A): %+v", dir)
	}
}

// sp: corrected-by may point at a part with the existing grain vocabulary.
//
// The locator uses the same grain the corrections already use — a region id, a
// page number, or an attest unit id — and it is persisted and returned. A whole
// document has an empty locator.
func TestCorrectedByPartGrain(t *testing.T) {
	js := tmpJudgements(t)
	const earlier, later = "a.pdf", "b.pdf"

	// Page grain, the way page_readings locates a correction.
	if err := js.PutRelation(Mark{
		A: earlier, B: later, Kind: MarkCorrectedBy, Locator: Locator{Page: 2},
	}); err != nil {
		t.Fatal(err)
	}
	m, _, _ := js.Relation(earlier, later)
	if m.Locator.Page != 2 || m.Locator.Region != "" || m.Locator.Unit != "" {
		t.Errorf("page grain not kept as one part: %+v", m.Locator)
	}

	// Re-ruling the pair at a different grain replaces the locator.
	if err := js.PutRelation(Mark{
		A: earlier, B: later, Kind: MarkCorrectedBy, Locator: Locator{Region: "p1-rc2"},
	}); err != nil {
		t.Fatal(err)
	}
	m, _, _ = js.Relation(earlier, later)
	if m.Locator.Region != "p1-rc2" || m.Locator.Page != 0 {
		t.Errorf("re-rule did not replace the locator: %+v", m.Locator)
	}

	// Unit grain.
	if err := js.PutRelation(Mark{
		A: earlier, B: later, Kind: MarkCorrectedBy, Locator: Locator{Unit: "p1-bbb"},
	}); err != nil {
		t.Fatal(err)
	}
	if m, _, _ = js.Relation(earlier, later); m.Locator.Unit != "p1-bbb" {
		t.Errorf("unit grain not kept: %+v", m.Locator)
	}

	// A whole-document ruling has no locator, and two parts at once is refused.
	if err := js.PutRelation(Mark{A: earlier, B: later, Kind: MarkCorrectedBy}); err != nil {
		t.Fatalf("a whole-document corrected-by is legal: %v", err)
	}
	if m, _, _ = js.Relation(earlier, later); m.Locator.Count() != 0 {
		t.Errorf("whole-document ruling must have an empty locator: %+v", m.Locator)
	}
	if err := js.PutRelation(Mark{
		A: earlier, B: later, Kind: MarkCorrectedBy,
		Locator: Locator{Page: 2, Region: "p1-rc2"},
	}); err == nil {
		t.Error("accepted a locator naming two parts at once")
	}
}

// sp: correction chains keep every link.
//
// Three documents, each correcting the last. The store must answer with BOTH
// links, each in its own direction, and not collapse the chain into a single
// winner over the first document.
func TestCorrectionChainKeepsLinks(t *testing.T) {
	js := tmpJudgements(t)
	const d1, d2, d3 = "2008-survey.pdf", "2022-03-survey.pdf", "2022-05-survey.pdf"
	// d2 corrects d1 (the shed location); d3 corrects d2 (the metes and bounds).
	if err := js.PutRelation(Mark{A: d1, B: d2, Kind: MarkCorrectedBy, Note: "shed location"}); err != nil {
		t.Fatal(err)
	}
	if err := js.PutRelation(Mark{A: d2, B: d3, Kind: MarkCorrectedBy, Note: "metes and bounds"}); err != nil {
		t.Fatal(err)
	}

	// All three documents still exist as rulings' subjects — none hidden.
	for _, doc := range []string{d1, d2, d3} {
		rels, err := js.RelationsFor(doc)
		if err != nil {
			t.Fatal(err)
		}
		if len(rels) == 0 {
			t.Errorf("%s is missing from the relations — corrected documents are not hidden", doc)
		}
	}

	// The middle document is the composition case: it corrects d1 AND is
	// corrected by d3. Both links must come back, each with its own direction.
	corrects, correctedBy, err := js.CorrectionChain(d2)
	if err != nil {
		t.Fatal(err)
	}
	if len(corrects) != 1 || len(correctedBy) != 1 {
		t.Fatalf("chain flattened: d2 corrects %d and is corrected by %d, want one of each", len(corrects), len(correctedBy))
	}
	// outward link: d1 corrected by d2 → A=d1, B=d2; d2 is the correcting (B) side.
	if corrects[0].DocIsA || corrects[0].A != d1 || corrects[0].B != d2 {
		t.Errorf("outward link wrong direction: %+v", corrects[0])
	}
	// inward link: d2 corrected by d3 → A=d2, B=d3; d2 is the corrected (A) side.
	if !correctedBy[0].DocIsA || correctedBy[0].A != d2 || correctedBy[0].B != d3 {
		t.Errorf("inward link wrong direction: %+v", correctedBy[0])
	}

	// From the END of the chain, the whole chain is reachable — two links out,
	// not one collapsed winner.
	allOut, allBy, err := js.CorrectionChain(d3)
	if err != nil {
		t.Fatal(err)
	}
	if len(allOut) != 2 || len(allBy) != 0 {
		t.Fatalf("end of chain: got %d outward / %d inward links, want 2/0", len(allOut), len(allBy))
	}
	// Each link keeps ITS direction: d2 corrected by d3, then d1 corrected by d2.
	if allOut[0].A != d2 || allOut[0].B != d3 || allOut[1].A != d1 || allOut[1].B != d2 {
		t.Errorf("links not in chain order with their own direction: %+v", allOut)
	}

	// From the START, the chain reaches forward: two links in, nothing out.
	startOut, startBy, err := js.CorrectionChain(d1)
	if err != nil {
		t.Fatal(err)
	}
	if len(startOut) != 0 || len(startBy) != 2 {
		t.Fatalf("start of chain: got %d outward / %d inward links, want 0/2", len(startOut), len(startBy))
	}
	// Inward from d1: d1 corrected by d2, then d2 corrected by d3.
	if startBy[0].A != d1 || startBy[0].B != d2 || startBy[1].A != d2 || startBy[1].B != d3 {
		t.Errorf("forward links not in chain order: %+v", startBy)
	}
}

// ── directional proposals from the document's own wording ─────────────

// sp: corrected-by is proposed from the wording and ruled by a person.
//
// Composition test: it reads the document's text (the read that yields the
// candidate), checks the candidate's kind and its quoted phrase, and checks
// the ABSENCE case — wording without the characteristic phrases yields no
// corrected-by candidate. It also checks the boundary of the split: the
// proposal carries a Kind, but nothing in this path writes it — a
// DirectionalProposal is not a Mark, and the store is empty after the
// read, so the ruling can only arrive from a person.
func TestCorrectedByWordingProposal(t *testing.T) {
	// The case the feature exists for, in the document's own voice: a later
	// survey that states on its face what it corrects.
	const text = `
THIS SURVEY IS A CORRECTION TO THE BOUNDARY OF LOT 'I' AS ORIGINALLY
RECORDED. FIELD WORK AND DEED RESEARCH HAVE CORRECTED THE INTENDED
LOCATION, WHICH IN FACT IS 25 FEET EAST.
`
	props := ProposeDirectional(text)
	var corr *DirectionalProposal
	for i := range props {
		if props[i].Kind == MarkCorrectedBy {
			corr = &props[i]
		}
	}
	if corr == nil {
		t.Fatalf("characteristic wording found no corrected-by candidate: %+v", props)
	}
	if corr.Phrase == "" {
		t.Error("the candidate must quote the wording that triggered it")
	}
	if !strings.Contains(strings.ToLower(corr.Why), "correction") {
		t.Errorf("the why must say what the document states: %s", corr.Why)
	}
	// The correction wording is not the invalidation wording: no stronger
	// candidate may ride along.
	for _, p := range props {
		if p.Kind == MarkInvalidatedBy {
			t.Errorf("corrected-by wording proposed invalidated-by: %+v", p)
		}
	}

	// Absence case: text that overlaps heavily with another document but
	// states nothing about correcting it yields no corrected-by candidate.
	plain := `
DEED OF CONVEYANCE. THIS INDENTURE made this 4th day of March, 2008,
between the undersigned parties of the first part and the grantee of the
second part, WITNESSETH: that the grantor has sold and conveyed a certain
lot in Havern County for the consideration of ten dollars.
`
	if props := ProposeDirectional(plain); len(props) != 0 {
		t.Errorf("plain deed wording must propose nothing: %+v", props)
	}

	// The ruling is a person's: the proposal is not a stored Mark, and the
	// read writes nothing to the judgement store.
	js := tmpJudgements(t)
	const earlier, later = "2008-survey.pdf", "2022-survey.pdf"
	_ = ProposeDirectional(text) // the read, as above
	rels, err := js.RelationsFor(earlier)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 0 {
		t.Fatalf("the machine's read recorded a ruling: %+v", rels)
	}
	// A person's ruling, recorded separately, is the only way the store learns
	// the kind.
	if err := js.PutRelation(Mark{A: earlier, B: later, Kind: MarkCorrectedBy}); err != nil {
		t.Fatal(err)
	}
	rels, err = js.RelationsFor(earlier)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 1 || rels[0].Kind != MarkCorrectedBy {
		t.Fatalf("the person's ruling did not land: %+v", rels)
	}
}

// sp: invalidated-by comes only from explicit words.
//
// Composition test: explicit words ('rescinded', 'vacated') yield the
// candidate; supersession wording, overlap wording and bare inference yield
// none. The person stores the direction, and the store keeps it.
func TestInvalidatedByExplicitWordsOnly(t *testing.T) {
	for _, word := range []string{"rescinded", "vacated", "of no further force and effect"} {
		props := ProposeDirectional(word)
		var inv *DirectionalProposal
		for i := range props {
			if props[i].Kind == MarkInvalidatedBy {
				inv = &props[i]
			}
		}
		if inv == nil {
			t.Errorf("explicit word %q found no invalidated-by candidate: %+v", word, props)
			continue
		}
		if inv.Phrase == "" {
			t.Errorf("the candidate must quote %q", word)
		}
	}

	// The traps: supersession is not explicit invalidation, overlap is not,
	// and a document that merely names an earlier one is not.
	for _, text := range []string{
		`THIS DEED SUPERSEDES THE PRIOR DEED OF THE SAME DATE.`,
		`THIS IS A REPLACEMENT FOR THE FORMERLY RECORDED INSTRUMENT.`,
		`THE PARTIES TO THE AGREEMENT, AS SET FORTH ABOVE.`,
		`THIS DOCUMENT REPRODUCES THE EXHIBIT FILED THERETOFORE.`,
	} {
		for _, p := range ProposeDirectional(text) {
			if p.Kind == MarkInvalidatedBy {
				t.Errorf("invalidated-by proposed without explicit words: %q → %+v", text, p)
			}
		}
	}

	// The person stores the direction, and the store keeps it: the later
	// document is the B side, and the read alone stores nothing.
	js := tmpJudgements(t)
	const earlier, later = "2008-order.pdf", "2022-vacatur.pdf"
	_ = ProposeDirectional("THE 2008 ORDER IS RESCINDED.")
	rels, err := js.RelationsFor(earlier)
	if err != nil {
		t.Fatal(err)
	}
	if len(rels) != 0 {
		t.Fatalf("the machine's read recorded a ruling: %+v", rels)
	}
	if err := js.PutRelation(Mark{A: earlier, B: later, Kind: MarkInvalidatedBy}); err != nil {
		t.Fatal(err)
	}
	m, ok, err := js.Relation(earlier, later)
	if err != nil || !ok {
		t.Fatalf("ruling not found (%v)", err)
	}
	if m.A != earlier || m.B != later || m.Kind != MarkInvalidatedBy {
		t.Errorf("direction not kept as the person stored it: %+v", m)
	}
}

// sp: seen-in and after keep their direction through PutRelation and replay.
//
// Composition test: it records both kinds with A sorting AFTER B (so any
// canonical-order normalization would flip them), reads them back in the
// recorded order and in reverse, reopens the store so the trail replays, and
// re-checks. It also checks the absence cases: an unruled pair is absent,
// and Supersedes/Locator on either new kind is refused and stores nothing.
func TestSeenInAndAfterKeepTheirDirectionThroughPutAndReplay(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "raglit-audit.jsonl")
	js, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	// A is the document seen; B is the container it was seen in. A > B, so
	// sorting the pair would swap seen and container.
	seen := Mark{A: "legal.pdf", B: "container.eml", Kind: MarkSeenIn, Note: "attachment"}
	// A is the successor; B is the predecessor it presupposes. A > B, so
	// sorting the pair would swap successor and predecessor.
	after := Mark{A: "z-reply.eml", B: "a-original.eml", Kind: MarkAfter, Note: "answers"}
	for _, m := range []Mark{seen, after} {
		if err := js.PutRelation(m); err != nil {
			t.Fatalf("PutRelation(%+v): %v", m, err)
		}
	}
	// Refused forms store nothing: Supersedes and Locator are not theirs.
	if err := js.PutRelation(Mark{A: seen.A, B: seen.B, Kind: MarkSeenIn, Supersedes: seen.A}); err == nil {
		t.Error("accepted Supersedes on a seen-in ruling")
	}
	if err := js.PutRelation(Mark{A: after.A, B: after.B, Kind: MarkAfter, Locator: Locator{Page: 1}}); err == nil {
		t.Error("accepted a Locator on an after ruling")
	}
	check := func(js *JudgementStore) {
		t.Helper()
		for _, want := range []Mark{seen, after} {
			for _, order := range [][2]string{{want.A, want.B}, {want.B, want.A}} {
				m, ok, err := js.Relation(order[0], order[1])
				if err != nil || !ok {
					t.Fatalf("Relation(%v): not found (%v)", order, err)
				}
				if m.A != want.A || m.B != want.B || m.Kind != want.Kind {
					t.Fatalf("Relation(%v): direction lost: got %+v, want A=%q B=%q kind=%q", order, m, want.A, want.B, want.Kind)
				}
			}
		}
		all, err := js.Relations()
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != 2 {
			t.Fatalf("two directional rulings became %d: %+v", len(all), all)
		}
		if _, ok, err := js.Relation("unruled-a.pdf", "unruled-b.pdf"); err != nil || ok {
			t.Errorf("unruled pair must be absent, got ok=%v err=%v", ok, err)
		}
	}
	check(js)
	js.Close()

	back, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	check(back)
}

// sp: seen-in and after replay from the trail without rebuilding, additively.
//
// Composition test: existing copy/version/unrelated rulings are recorded
// first, then seen-in and after, the store is reopened (replay from
// raglit-audit.jsonl, no rebuild step exists), and every ruling — the old
// kinds unchanged, including a copy's canonical order and a version's
// Supersedes — is asserted. History shows one trail event per pair, and a
// second reopen changes nothing.
func TestSeenInAndAfterReplayFromTheTrailWithoutRebuilding(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(dir, "raglit-audit.jsonl")
	js, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	puts := []Mark{
		{A: "z-copy.pdf", B: "a-copy.pdf", Kind: MarkCopy},
		{A: "a-version.pdf", B: "b-version.pdf", Kind: MarkVersion, Supersedes: "b-version.pdf"},
		{A: "a-unrelated.pdf", B: "b-unrelated.pdf", Kind: MarkUnrelated},
		{A: "exhibit.pdf", B: "bundle.pdf", Kind: MarkSeenIn},
		{A: "part2.pdf", B: "part1.pdf", Kind: MarkAfter},
	}
	for _, m := range puts {
		if err := js.PutRelation(m); err != nil {
			t.Fatalf("PutRelation(%+v): %v", m, err)
		}
	}
	js.Close()

	assertAll := func(js *JudgementStore) {
		t.Helper()
		all, err := js.Relations()
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != len(puts) {
			t.Fatalf("replay produced %d rulings, want %d: %+v", len(all), len(puts), all)
		}
		byKind := map[MarkKind]Mark{}
		for _, m := range all {
			byKind[m.Kind] = m
		}
		if m := byKind[MarkCopy]; m.A != "a-copy.pdf" || m.B != "z-copy.pdf" {
			t.Errorf("existing copy event changed by replay: %+v", m)
		}
		if m := byKind[MarkVersion]; m.Supersedes != "b-version.pdf" {
			t.Errorf("existing version event changed by replay: %+v", m)
		}
		if _, ok := byKind[MarkUnrelated]; !ok {
			t.Errorf("existing unrelated event lost: %+v", all)
		}
		if m := byKind[MarkSeenIn]; m.A != "exhibit.pdf" || m.B != "bundle.pdf" {
			t.Errorf("seen-in did not replay with direction: %+v", m)
		}
		if m := byKind[MarkAfter]; m.A != "part2.pdf" || m.B != "part1.pdf" {
			t.Errorf("after did not replay with direction: %+v", m)
		}
		for _, want := range []Mark{{A: "exhibit.pdf", B: "bundle.pdf", Kind: MarkSeenIn}, {A: "part2.pdf", B: "part1.pdf", Kind: MarkAfter}} {
			hist, err := js.History("relation", pairKey(want.A, want.B))
			if err != nil {
				t.Fatal(err)
			}
			if len(hist) != 1 || hist[0].Relation == nil || hist[0].Relation.Kind != want.Kind {
				t.Errorf("history for %s/%s: want one %q event, got %+v", want.A, want.B, want.Kind, hist)
			}
		}
		if _, ok, err := js.Relation("never-ruled-a.pdf", "never-ruled-b.pdf"); err != nil || ok {
			t.Errorf("unruled pair must stay absent after replay, got ok=%v err=%v", ok, err)
		}
	}

	back, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	assertAll(back)
	back.Close()
	// A second replay of the same trail lands in the same place: nothing was
	// rebuilt, migrated or rewritten to make the new kinds appear.
	again, err := OpenJudgements(audit)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	assertAll(again)
}
