package raglit

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// What a pair of overlapping documents IS, as opposed to how much text they share.
//
// similar.go answers the measurable question: how much of A occurs in B, where,
// and what differs. It deliberately stops there. Relation ("duplicate",
// "probe-inside-match") describes the OVERLAP, and the same overlap carries two
// meanings that have to be acted on differently:
//
//	COPY     the same instrument again. A scan of a PDF already held, an exhibit
//	         reproduced inside a filing. Nothing new; cite whichever is cleaner.
//	VERSION  the same instrument, filed or corrected differently. A re-recorded
//	         deed, an amended commitment, a second declaration. BOTH matter, and
//	         which one governs is the question.
//
// Calling a version a copy loses the amendment. Calling a copy a version invents
// a dispute. No coverage number separates them — a 0.97 alignment is equally
// consistent with either — so the separation has to come from WHAT disagrees,
// and then from a person.
//
// This file holds the SHAPE of a ruling and the proposal that precedes it; the
// storage is judgements.go. Rulings are durable — the one thing here that cannot
// be recomputed from the corpus — so they live in their own database beside the
// documents rather than in the index, which is derived, gitignored, per-machine
// and thrown away by a reindex.

// MarkKind is a person's ruling on an overlapping pair.
type MarkKind string

const (
	// MarkCopy — the same instrument, with no substantive difference. Whichever
	// copy is more legible is the one to cite; the other is redundant.
	MarkCopy MarkKind = "copy"
	// MarkVersion — the same instrument, differing in substance. Both are
	// evidence, and Supersedes records which one governs when that is known.
	MarkVersion MarkKind = "version"
	// MarkUnrelated — the overlap is real but means nothing: shared county forms,
	// a quoted paragraph, a common exhibit. Recorded rather than left blank so the
	// pair stops coming back as an open question.
	MarkUnrelated MarkKind = "unrelated"

	// The kinds below are DIRECTIONAL, and that is what sets them apart from
	// the three above: copy, version and unrelated read the same either way, so
	// a pair is one fact and the sides are stored in canonical order. corrected-
	// by, invalidated-by, seen-in and after do not: which side is which IS the
	// content. The pair is not sorted, and the store never collapses it.
	//
	// MarkCorrectedBy — the earlier document STANDS; a specific thing in it is
	// wrong, and B states the right answer. A corrected document is still
	// evidence — it is what the dispute is about — so it is never hidden or
	// greyed out by this ruling.
	MarkCorrectedBy MarkKind = "corrected-by"
	// MarkInvalidatedBy — the earlier document NO LONGER GOVERNS AT ALL:
	// rescinded, vacated. The stronger claim, and the one a machine may propose
	// only from explicit words and never from supersession or overlap.
	MarkInvalidatedBy MarkKind = "invalidated-by"
	// MarkSeenIn — A was OBSERVED inside B: an attachment in an email, an
	// exhibit bound into a filing, a forward quoting its ancestor. A is the
	// document seen, B is the document it was seen in. It relates two documents
	// that already exist and mints no identity — that is what separates it
	// from a slice, which declares a page range to be a document of its own.
	// It is not a copy: A and B are different documents.
	MarkSeenIn MarkKind = "seen-in"
	// MarkAfter — A PRESUPPOSES B: a reply needs the message it answers, part
	// 2 needs part 1. A is the successor, B the predecessor. It is a DAG edge,
	// not a line and not a supersession: two documents after the same
	// predecessor branch, and neither governs the other. It asserts nothing
	// about whether A contains B.
	MarkAfter MarkKind = "after"
)

// Directional reports whether the kind's content lives in which side is which.
// Those kinds are stored as given, never in canonical order.
func (k MarkKind) Directional() bool {
	return k == MarkCorrectedBy || k == MarkInvalidatedBy || k == MarkSeenIn || k == MarkAfter
}

// Locator names a PART of a document, in the grain vocabulary the corrections
// already use: a region id (regionread's region labels), a page number
// (page_readings), or an attest unit id (attest.Corrected). Empty is a whole-
// document ruling.
type Locator struct {
	// Region is the region id of the part, when the grain is a region.
	Region string `json:"region,omitempty"`
	// Page is the page number, when the grain is a page (1, like PageCorrection).
	Page int `json:"page,omitempty"`
	// Unit is the attest unit id, when the grain is a claim unit.
	Unit string `json:"unit,omitempty"`
}

// Count reports how many of the locator's fields are set. A part is one thing,
// so a locator names at most one of them.
func (l Locator) Count() int {
	n := 0
	if l.Region != "" {
		n++
	}
	if l.Page != 0 {
		n++
	}
	if l.Unit != "" {
		n++
	}
	return n
}

// Mark is one ruling on a pair of documents.
//
// A and B are index-relative document paths, ORDER-NORMALIZED (A < B) so the pair
// is one fact rather than two and is found from either side. Supersedes is not
// normalized — it names a side, and which side is the whole content of an
// ordering.
//
// The directional kinds (corrected-by, invalidated-by, seen-in, after) are the
// exception to the normalization: for them the sides as given are the content —
// A is the corrected or invalidated document and B the one that does it, A is
// the document seen and B the one it was seen in, A is the successor and B the
// predecessor it presupposes. The store keeps them as recorded, because
// sorting the pair away would lose the whole content.
type Mark struct {
	A    string   `json:"a"`
	B    string   `json:"b"`
	Kind MarkKind `json:"kind"`
	// Supersedes is the path that GOVERNS, for a version pair whose order is
	// known. Empty means the pair is two versions with no ruling on precedence —
	// a real and common state (two undated drafts), not a missing field.
	Supersedes string `json:"supersedes,omitempty"`
	// Locator is where IN A the correction or invalidation bites, for a
	// corrected-by or invalidated-by ruling at the part grain. Empty is the
	// whole document. seen-in and after are whole-document rulings and carry
	// no locator.
	Locator Locator `json:"locator,omitempty"`
	Note    string  `json:"note,omitempty"`
	By      string  `json:"by,omitempty"`
	At      string  `json:"at,omitempty"`

	// The evidence as it stood when the ruling was made, so a later reader can
	// see what was in front of the person. Not used for anything: a ruling is not
	// re-derived from these, it is quoted.
	Relation Relation `json:"relation,omitempty"`
	Coverage float64  `json:"coverage,omitempty"`
}

// pairKey identifies a pair independent of the order it was given in.
func pairKey(a, b string) string {
	if b < a {
		a, b = b, a
	}
	return a + "\x00" + b
}

// orderedPairKey identifies a pair the way it was given. A directional ruling
// lives in this order: which side is which is the content.
func orderedPairKey(a, b string) string { return a + "\x00" + b }

// Normalize puts a mark's two sides in canonical order. Supersedes is untouched.
//
// A directional kind is returned UNCHANGED: its sides are not a pair to be
// sorted, and sorting them would delete which document is the corrected one.
func (m Mark) Normalize() Mark {
	if !m.Kind.Directional() && m.B < m.A {
		m.A, m.B = m.B, m.A
	}
	return m
}

// Other returns the side of the pair that is not doc, and whether doc is in it.
func (m Mark) Other(doc string) (string, bool) {
	switch doc {
	case m.A:
		return m.B, true
	case m.B:
		return m.A, true
	}
	return "", false
}

// LegacyRelationsPath is the append-only file rulings used to live in, kept
// only so an existing corpus can be migrated into the database once.
func LegacyRelationsPath(projectDir string) string {
	return filepath.Join(projectDir, "relations.jsonl")
}

// ReadLegacyRelations parses the retired relations.jsonl. Later lines win, as
// the append-only format intended. Missing file is not an error.
func ReadLegacyRelations(path string) ([]Mark, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	seen := map[string]Mark{}
	var order []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var m Mark
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, n, err)
		}
		if m.A == "" || m.B == "" {
			return nil, fmt.Errorf("%s:%d: a mark needs both sides", path, n)
		}
		m = m.Normalize()
		k := m.A + "\x00" + m.B
		if _, ok := seen[k]; !ok {
			order = append(order, k)
		}
		seen[k] = m
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make([]Mark, 0, len(order))
	for _, k := range order {
		out = append(out, seen[k])
	}
	return out, nil
}

// check validates a ruling independently of where it is stored. Extracted from
// the old append-only writer so the database and any future writer enforce one
// definition rather than two that drift.
func (m Mark) check() error {
	if m.A == "" || m.B == "" {
		return fmt.Errorf("a mark needs both sides")
	}
	if m.A == m.B {
		return fmt.Errorf("a document cannot be a %s of itself", m.Kind)
	}
	switch m.Kind {
	case MarkCopy, MarkVersion, MarkUnrelated, MarkCorrectedBy, MarkInvalidatedBy, MarkSeenIn, MarkAfter:
	default:
		return fmt.Errorf("unknown kind %q (want copy, version, unrelated, corrected-by, invalidated-by, seen-in or after)", m.Kind)
	}
	if m.Kind.Directional() {
		if m.Supersedes != "" {
			return fmt.Errorf("a %s ruling carries its order in the sides; Supersedes is for versions", m.Kind)
		}
		switch m.Kind {
		case MarkCorrectedBy, MarkInvalidatedBy:
			if n := m.Locator.Count(); n > 1 {
				return fmt.Errorf("a locator names ONE part — a region, a page or a unit — got %d", n)
			}
		case MarkSeenIn, MarkAfter:
			if m.Locator.Count() > 0 {
				return fmt.Errorf("a %s ruling is whole-document; only corrected-by and invalidated-by locate a part", m.Kind)
			}
		}
	}
	if !m.Kind.Directional() && m.Locator.Count() > 0 {
		return fmt.Errorf("only corrected-by and invalidated-by locate a part; %s rules on the whole document", m.Kind)
	}
	if m.Supersedes != "" {
		if m.Kind != MarkVersion {
			return fmt.Errorf("only a version pair can have a superseding side")
		}
		if m.Supersedes != m.A && m.Supersedes != m.B {
			return fmt.Errorf("superseding side %q is not one of the pair", m.Supersedes)
		}
	}
	return nil
}

// ── proposing ──────────────────────────────────────────────────────────

// Proposal is what raglit thinks a pair is, and why. It is never written to
// relations.jsonl: a proposal is an argument put in front of a person, and the
// file holds rulings.
type Proposal struct {
	Kind MarkKind `json:"kind"`
	// Why is the evidence in one line, for a person deciding. Written to be read
	// aloud in a review, not parsed.
	Why string `json:"why"`
	// Confident is whether this can be acted on without reading the documents.
	// Only exact-byte and near-exact alignment reach it.
	Confident bool `json:"confident"`
}

// yearRe matches a plausible four-digit year, and dateRe a numeric date. A
// disagreement in one of these is the strongest single signal that two copies of
// an instrument are two FILINGS of it.
var (
	yearRe = regexp.MustCompile(`^(19|20)\d{2}$`)
	dateRe = regexp.MustCompile(`^\d{1,2}[/-]\d{1,2}[/-]\d{2,4}$`)
)

// DirectionalProposal is a candidate directional ruling read from the
// document's own words, as opposed to Propose, which reads the overlap. The two
// answer different questions — Propose says what a pair IS, and this says what
// one document STATES about another — and a document can state one while the
// overlap says nothing: the correcting survey and the survey it corrects share
// a paragraph of recitals, not an alignment.
//
// Like Proposal it is never stored: it is the argument a person is put in front
// of. Recording the MarkKind is a person's action (the `mark` command), and
// nothing in this package writes a directional ruling on a machine's say-so.
type DirectionalProposal struct {
	Kind MarkKind `json:"kind"`
	// Phrase is the wording that triggered the candidate, quoted, so the person
	// ruling sees what the document says.
	Phrase string `json:"phrase"`
	// Why is one line for the person: what the document states, and that it is
	// a candidate, not a ruling.
	Why string `json:"why"`
}

// The two phrase sets are deliberately different in strength, and the
// distinction is the whole of invalidated-by's guard.
//
// Corrected-by wording is characteristic and mild: a document announces that it
// corrects something. The surveyor's note "is not correct with respect to the
// neighbor's shed" is in this set — it says a specific thing in a standing
// document is wrong, which is exactly what corrected-by records.
var correctedByPhraseRe = regexp.MustCompile(`(?i)\b(?:is a correction to|is a corrected version of|has corrected|this .{0,30}?survey corrects|is not correct with respect to)\b`)

// Invalidated-by is the stronger claim — the earlier document no longer governs
// at all — and it comes only from explicit words that say so: rescinded,
// vacated. "Superseded" is deliberately NOT here: two surveys of the same
// ground do not invalidate each other by existing, and supersession says the
// later one governs, not that the earlier one is dead. "Of no further force
// and effect" is included because it states the consequence in words rather
// than leaving it to inference.
var invalidatedByPhraseRe = regexp.MustCompile(`(?i)\b(?:rescinded|vacated|of no further force and effect)\b`)

// ProposeDirectional reads a document's own text and yields the directional
// candidates its wording states. Supersession, overlap and inference produce
// none: the function looks only at the phrases above, and nothing else in the
// package calls it on anything but the document's text.
//
// A document may state both (it corrects one instrument and rescinds
// another), so the result is a list, and both kinds are returned when both
// wordings are present. A document that states neither yields an empty list,
// which is the normal case.
func ProposeDirectional(text string) []DirectionalProposal {
	var out []DirectionalProposal
	if m := correctedByPhraseRe.FindString(text); m != "" {
		out = append(out, DirectionalProposal{
			Kind:   MarkCorrectedBy,
			Phrase: m,
			Why:    fmt.Sprintf("the document states it is a correction: %q — a candidate for corrected-by; a person records the ruling", m),
		})
	}
	if m := invalidatedByPhraseRe.FindString(text); m != "" {
		out = append(out, DirectionalProposal{
			Kind:   MarkInvalidatedBy,
			Phrase: m,
			Why:    fmt.Sprintf("the document says so in explicit words: %q — a candidate for invalidated-by; a person records the ruling", m),
		})
	}
	return out
}

// Propose reads a computed match and says what the pair probably is.
//
// The rule, and why it is this rule.
//
// Coverage decides whether the two are the same instrument at all; it cannot
// decide copy versus version, because a re-recorded deed and a scan of a deed
// both align at 0.97. What decides that is the SHAPE of the disagreement, and
// there are two kinds of disagreement in this corpus that look alike in a score
// and mean opposite things:
//
//	OCR NOISE      diffuse, alphabetic, one-sided. The 2008 lot certification
//	               reads "LAURENCE MOONION" for Clarence Brannock. Nothing was
//	               refiled; a scan was read badly. This is a COPY.
//	A SUBSTITUTION localized, numeric, and PAIRED — a number present only on one
//	               side sits against a different number present only on the other.
//	               An auditor file number, a distance, a date. Something was
//	               changed and filed. This is a VERSION.
//
// So the test for a version is paired numeric disagreement: tokens exclusive to
// each side, on BOTH sides. A number dropped from one side only is an omission,
// which OCR produces constantly, and does not qualify.
//
// This is a heuristic and it is allowed to be, because nothing acts on it — it
// proposes, a person rules, and the ruling is what gets stored. Its job is to
// put the right pairs and the right evidence in front of that person, not to be
// right on its own. Where it cannot tell, it says so rather than guessing.
func Propose(m DocMatch) Proposal {
	numeric := pairedNumericDisagreement(m.NumericOnlyInProbe, m.NumericOnlyInMatch)
	dated := hasDateLike(m.NumericOnlyInProbe) && hasDateLike(m.NumericOnlyInMatch)

	switch m.Relation {
	case RelIdentical:
		// Identical is decided on the text itself, and no disagreement survives
		// it. Nothing to weigh.
		return Proposal{Kind: MarkCopy, Why: "the two texts are the same", Confident: true}

	case RelDuplicate, RelProbeInside, RelMatchInside:
		// Say how much of the larger document the smaller one occupies.
		//
		// Without it a containment reads as "these are the same document", and a
		// 1,004-character preapproval letter inside a 156,321-character purchase
		// agreement is not that — it is a sub-document we already hold. The bare
		// word "copy" is true of the CONTENT and misleading about the pair, and
		// the person ruling needs to know which of the two they are looking at.
		where := "each is substantially the whole of the other"
		if m.Relation == RelProbeInside {
			where = fmt.Sprintf("the probe occurs whole inside the match, as %s of it", pct(m.BlockCoverMatch))
		} else if m.Relation == RelMatchInside {
			where = fmt.Sprintf("the match occurs whole inside the probe, as %s of it", pct(m.BlockCoverProbe))
		}
		switch {
		case dated:
			return Proposal{Kind: MarkVersion, Why: fmt.Sprintf(
				"%s, but a date differs across the aligned text (%s vs %s) — a refiling, not a second scan",
				where, joinFew(datesIn(m.NumericOnlyInProbe)), joinFew(datesIn(m.NumericOnlyInMatch)))}
		case numeric:
			return Proposal{Kind: MarkVersion, Why: fmt.Sprintf(
				"%s, but numbers differ on both sides across the aligned text (%s vs %s) — something was changed and filed",
				where, joinFew(m.NumericOnlyInProbe), joinFew(m.NumericOnlyInMatch))}
		case len(m.NumericOnlyInProbe)+len(m.NumericOnlyInMatch) > 0:
			// One-sided numeric loss. Almost always a failed read, but this is
			// exactly where a real deletion hides, so it does not get a confident
			// copy and the numbers are named.
			return Proposal{Kind: MarkCopy, Why: fmt.Sprintf(
				"%s; numbers missing from one side only (%s) — usually a failed read, but check them",
				where, joinFew(append(append([]string{}, m.NumericOnlyInProbe...), m.NumericOnlyInMatch...)))}
		default:
			return Proposal{Kind: MarkCopy, Why: where + ", with no numeric disagreement", Confident: m.Relation == RelDuplicate && m.Jaccard > 0.9}
		}

	default:
		// Overlap. Shared forms, a quotation, a common exhibit. Proposing
		// "unrelated" here is a claim about meaning that the numbers do not
		// support, so it stays open with the reason visible.
		return Proposal{Kind: "", Why: fmt.Sprintf(
			"they share passages (%d chars) without either containing the other — a quotation, a shared exhibit, or common forms",
			m.MatchedChars)}
	}
}

// pairedNumericDisagreement reports tokens exclusive to each side, on both
// sides — a substitution rather than an omission.
func pairedNumericDisagreement(a, b []string) bool {
	return len(a) > 0 && len(b) > 0
}

func hasDateLike(toks []string) bool { return len(datesIn(toks)) > 0 }

func datesIn(toks []string) []string {
	var out []string
	for _, t := range toks {
		if yearRe.MatchString(t) || dateRe.MatchString(t) {
			out = append(out, t)
		}
	}
	return out
}

// pct renders a fraction for a person. Below a tenth of a percent it says so
// rather than rounding to "0%", which reads as "none" when it means "tiny".
func pct(f float64) string {
	switch {
	case f <= 0:
		return "an unmeasured share"
	case f < 0.001:
		return "under 0.1%"
	case f < 0.01:
		return fmt.Sprintf("%.1f%%", f*100)
	default:
		return fmt.Sprintf("%.0f%%", f*100)
	}
}

// joinFew renders at most three tokens, because the point is to show a person
// what kind of thing differs, not to reproduce the diff.
func joinFew(toks []string) string {
	if len(toks) == 0 {
		return "none"
	}
	sort.Strings(toks)
	if len(toks) > 3 {
		return strings.Join(toks[:3], ", ") + fmt.Sprintf(" (+%d more)", len(toks)-3)
	}
	return strings.Join(toks, ", ")
}
