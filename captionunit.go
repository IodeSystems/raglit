package raglit

import "github.com/iodesystems/raglit/attest"

// CaptionUnit builds the attestable unit for a document's caption
// (gen_name) as written from a transcript (gen_text_hash).
//
// The unit is a pure function of those two stored values, recomputed on
// read rather than stored in a column: the same caption over the same
// transcript always builds the same unit, and a changed caption — or the
// same caption written from a changed transcript — builds a different
// one. Its id is therefore a content hash, and verdicts recorded against
// an earlier caption orphan instead of attaching to a claim nobody
// ruled on, exactly as for question+answer units. The locator is
// document-level (span 0:0, no page): a caption is about the whole
// document, not a passage in it.
func CaptionUnit(genName, genTextHash string) attest.Unit {
	return attest.Unit{
		Text:     genName,
		Label:    "caption",
		Locator:  attest.Locator{Span: &attest.Span{From: 0, To: 0}},
		Evidence: genTextHash,
	}
}

// CaptionUnitID is the content address of the caption unit for
// (genName, genTextHash): attest.UnitID over CaptionUnit. It is the key
// correction and citation entries in the attestations log use.
func CaptionUnitID(genName, genTextHash string) string {
	return attest.UnitID(CaptionUnit(genName, genTextHash))
}
