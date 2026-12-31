package raglit

import (
	"testing"

	"github.com/iodesystems/raglit/attest"
)

func TestCaptionUnitID_IsContentHashOfNameAndTextHash(t *testing.T) {
	const name, hash = "Escrow agreement", "sha256:transcript-v1"

	u := CaptionUnit(name, hash)
	if u.Text != name || u.Label != "caption" || u.Evidence != hash {
		t.Fatalf("CaptionUnit = %+v, want text=%q label=caption evidence=%q", u, name, hash)
	}
	if u.Locator.Span == nil || u.Locator.Span.From != 0 || u.Locator.Span.To != 0 ||
		u.Locator.Time != nil || u.Locator.Area != nil || u.Locator.Binding != nil {
		t.Fatalf("locator = %+v, want document-level span 0:0 only", u.Locator)
	}
	if got, want := CaptionUnitID(name, hash), attest.UnitID(u); got != want {
		t.Fatalf("CaptionUnitID(%q, %q) = %q, want attest.UnitID(CaptionUnit) = %q", name, hash, got, want)
	}
	// Stable: recomputing from the same stored values gives the same id.
	if CaptionUnitID(name, hash) != CaptionUnitID(name, hash) {
		t.Fatal("same gen_name/gen_text_hash gave different ids")
	}
	// A changed caption is a different unit.
	if CaptionUnitID("Amended escrow agreement", hash) == CaptionUnitID(name, hash) {
		t.Fatal("changed gen_name kept caption id")
	}
	// The same caption written from a changed transcript is a different unit.
	if CaptionUnitID(name, "sha256:transcript-v2") == CaptionUnitID(name, hash) {
		t.Fatal("changed gen_text_hash kept caption id")
	}
	// Empty/absent inputs hash too, but to ids distinct from any real caption.
	if CaptionUnitID("", "") == CaptionUnitID(name, hash) ||
		CaptionUnitID(name, "") == CaptionUnitID(name, hash) ||
		CaptionUnitID("", hash) == CaptionUnitID(name, hash) {
		t.Fatal("empty gen_name or gen_text_hash collided with a real caption id")
	}
}
