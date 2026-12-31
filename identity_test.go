package raglit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iodesystems/agentkit/llm"
	"github.com/iodesystems/raglit/attest"
)

// identityChatter answers with the next canned reply per call, so a fix loop can
// be driven from a test.
type identityChatter struct {
	replies []string
	calls   int
	prompts []string
	opts    []*llm.ChatOpts
}

func (c *identityChatter) ChatStream(_ context.Context, msgs []llm.Message, _ []llm.ToolDef,
	o *llm.ChatOpts) (<-chan llm.StreamChunk, error) {
	c.opts = append(c.opts, o)
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Content)
		for _, p := range m.Parts {
			b.WriteString(p.Text)
		}
	}
	c.prompts = append(c.prompts, b.String())
	i := c.calls
	c.calls++
	if i >= len(c.replies) {
		i = len(c.replies) - 1
	}
	return streamReply(c.replies[i]), nil
}

// A body long enough to be worth identifying, and named nothing like what it is
// — the case this whole feature exists for.
const psaText = `PURCHASE AND SALE AGREEMENT dated May 25, 2021 between ARDLEY, buyer,
and BRANNOCK, seller, for the property at 1440 North Northlea Road. The buyer
agrees to purchase the described parcel for the sum stated in Section 2, closing
on or before July 1, 2021, with title to be conveyed by statutory warranty deed.`

func TestIdentify_ReturnsCaptionSummaryKind(t *testing.T) {
	c := &identityChatter{replies: []string{
		`{"name":"2021-05-25 Form 21 purchase and sale agreement (Ardley/Brannock)",
		  "summary":"The buyer's signed offer for 1440 North Northlea Road, dated April 9 2019, between Ardley and Brannock, closing June 3 2019.",
		  "kind":"agreement",
		  "content_tags":["purchase agreement","property transfer","escrow closing"],
		  "role_tags":["reference"]}`,
	}}
	id, err := NewIdentifier(c, "test-model").Identify(context.Background(), IdentityAsk{Text: psaText})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(id.Name, "purchase and sale agreement") {
		t.Errorf("name = %q", id.Name)
	}
	if id.Kind != "legal:agreement" || id.Source != IdentityByMachine || id.Model != "test-model" || id.At == 0 {
		t.Errorf("identity = %+v", id)
	}
	if len(id.ContentTags) != 3 || id.ContentTags[0] != "purchase agreement" {
		t.Errorf("content_tags = %v", id.ContentTags)
	}
	if len(id.RoleTags) != 1 || id.RoleTags[0] != "reference" {
		t.Errorf("role_tags = %v", id.RoleTags)
	}
	// The filename is deliberately never sent: a model handed "Lead-Based
	// Paint.pdf" hedges toward it, which reproduces the failure being fixed.
	if strings.Contains(strings.ToLower(c.prompts[0]), ".pdf") {
		t.Error("the prompt carried a filename")
	}
}

func TestIdentify_FixLoopOnAnInventedKind(t *testing.T) {
	c := &identityChatter{replies: []string{
		`{"name":"A letter about the fence","summary":"A letter from the surveyor about the fence line, dated 1994, sent to the county.","kind":"missive",
		  "content_tags":["fence line","surveyor correspondence","property boundary"],
		  "role_tags":["reference"]}`,
		`{"name":"1994 surveyor letter re fence line","summary":"A letter from the surveyor about the fence line, dated 1994, sent to the county.","kind":"correspondence",
		  "content_tags":["fence line","surveyor correspondence","property boundary"],
		  "role_tags":["reference"]}`,
	}}
	id, err := NewIdentifier(c, "m").Identify(context.Background(), IdentityAsk{Text: psaText})
	if err != nil {
		t.Fatal(err)
	}
	if id.Kind != "legal:correspondence" {
		t.Errorf("kind = %q", id.Kind)
	}
	if c.calls != 2 {
		t.Errorf("calls = %d, want 2 (the first answer should have been refused)", c.calls)
	}
	if !strings.Contains(c.prompts[1], "kind") {
		t.Error("the retry did not tell the model what was wrong")
	}
}

func TestIdentify_ErrorsRatherThanGuessing(t *testing.T) {
	// A model that will not produce a usable answer must yield NO identity. A
	// wrong caption stated with a machine's confidence is worse than none.
	c := &identityChatter{replies: []string{`{"name":"","summary":"","kind":"","content_tags":[],"role_tags":[]}`}}
	if _, err := NewIdentifier(c, "m").Identify(context.Background(), IdentityAsk{Text: psaText}); err == nil {
		t.Fatal("want an error, got an identity")
	}
	var short *ErrIdentityTooShort
	if _, err := NewIdentifier(c, "m").Identify(context.Background(), IdentityAsk{Text: "hi"}); !errors.As(err, &short) {
		t.Fatalf("short document: err = %v, want ErrIdentityTooShort", err)
	}
}

func TestNormalizeKind(t *testing.T) {
	for in, want := range map[string]string{
		"deed": "legal:deed", "Court Filing": "legal:court-filing", "letter": "legal:correspondence",
		"E-Mail": "legal:correspondence", "contract": "legal:agreement", "plat": "legal:survey",
		"REPORT.": "legal:analysis", "other": "legal:other", "legal:court-filing": "legal:court-filing",
		"code:entrypoint": "code:entrypoint", "docs:plan": "docs:plan",
	} {
		got, ok := NormalizeKind(in)
		if !ok || got != want {
			t.Errorf("NormalizeKind(%q) = %q,%v; want %q", in, got, ok, want)
		}
	}
	if _, ok := NormalizeKind("thingamajig"); ok {
		t.Error("an invented kind was accepted — the vocabulary is supposed to be closed")
	}
}

func TestIdentityExcerpt_MarksTheGap(t *testing.T) {
	long := strings.Repeat("a ", identityHeadChars) + "MIDDLE" + strings.Repeat("z ", identityTailChars)
	got := identityExcerpt(long)
	if len(got) >= len(long) {
		t.Fatal("a long document was not bounded")
	}
	if !strings.Contains(got, "…the middle of this document is not shown…") {
		t.Error("the cut was not marked — the model reads across it as continuous prose")
	}
	if !strings.HasSuffix(strings.TrimSpace(got), "z") {
		t.Error("the tail was dropped; a document that is several things stapled together needs its end")
	}
	if short := "a short instrument"; identityExcerpt(short) != short {
		t.Error("a short document should pass through whole")
	}
}

// storeWithDoc is an in-memory index holding one two-page document.
func storeWithDoc(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.Ingest(context.Background(), Document{
		Path: "/corpus/0428_001.pdf", Title: "0428_001.pdf",
		Fragments: []Fragment{{Page: 1, Ord: 0, Text: psaText}, {Page: 2, Ord: 0, Text: "Signature page."}},
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func machineIdentity() DocIdentity {
	return DocIdentity{
		Name:    "2021-05-25 Form 21 purchase and sale agreement (Ardley/Brannock)",
		Summary: "The executed purchase and sale agreement for 1440 North Northlea Road.",
		Kind:    "agreement", Source: IdentityByMachine, Model: "m", At: 1,
		ContentTags: []string{"purchase agreement", "property transfer", "escrow closing"},
		RoleTags:    []string{"reference"},
	}
}

func TestIdentity_IndexedButNotPartOfTheDocument(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	if err := s.SetDocumentIdentity(ctx, "/corpus/0428_001.pdf", machineIdentity()); err != nil {
		t.Fatal(err)
	}

	// Findable BY the summary: the body never says "Form 21".
	hits, err := s.Search("Form 21", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %d, want 1 (the summary should be searchable)", len(hits))
	}
	if hits[0].Origin != fragOriginIdentity || !hits[0].IsDescription() {
		t.Errorf("hit origin = %q — a hit on a paraphrase must say so", hits[0].Origin)
	}
	if !strings.Contains(hits[0].Text, "NOT the document's own words") {
		t.Error("the fragment text does not carry its own provenance")
	}

	// But NOT part of the document's text, on any path that reassembles it.
	c, err := s.DocText("/corpus/0428_001.pdf", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(c.Text, "Form 21") || len(c.Pages) != 2 {
		t.Errorf("DocText picked up the identity fragment: pages=%d text=%q", len(c.Pages), c.Text)
	}
	tp, err := s.TruePages("/corpus/0428_001.pdf")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range tp {
		if strings.Contains(p.Text, "Form 21") {
			t.Errorf("TruePages picked up the identity fragment on page %d", p.Page)
		}
	}
	docs, err := s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	if docs[0].Fragments != 2 {
		t.Errorf("fragment count = %d, want 2 — the caption is not one of the document's fragments", docs[0].Fragments)
	}
	if docs[0].GenName == "" || docs[0].GenKind != "agreement" {
		t.Errorf("document list does not carry the caption: %+v", docs[0])
	}
}

func TestSetDocumentIdentity_ReplacesRatherThanAccumulates(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := s.SetDocumentIdentity(ctx, "/corpus/0428_001.pdf", machineIdentity()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM fragments WHERE origin=?`, fragOriginIdentity).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("identity fragments = %d, want 1", n)
	}
}

func TestCommitDoc_KeepsIdentityAndItsFragmentAcrossAReingest(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	// A real file: commitDoc marks the document as read from one, and a
	// document whose file is gone is out of search (prune.go).
	doc := filepath.Join(t.TempDir(), "0428_001.pdf")
	if err := os.WriteFile(doc, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.Ingest(ctx, Document{Path: doc, Title: "0428_001.pdf",
		Fragments: []Fragment{{Page: 1, Ord: 0, Text: psaText}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDocumentIdentity(ctx, doc, machineIdentity()); err != nil {
		t.Fatal(err)
	}
	// A re-ingest wipes the document's fragments. The caption must survive, and
	// so must the fragment that makes it searchable — columns saying one thing
	// while nothing is indexed is the half-state to avoid.
	if err := s.commitDoc(doc, "0428_001.pdf", "text-overlap", "r",
		[]stagedFrag{{page: 1, ord: 0, text: "fresh text"}}, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	id, err := s.DocumentIdentity(doc)
	if err != nil || id.Empty() {
		t.Fatalf("identity lost on re-ingest: %+v %v", id, err)
	}
	hits, err := s.Search("Form 21", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("summary no longer searchable after re-ingest: %d hits, %v", len(hits), err)
	}
}

func TestCommitDoc_APersonsCaptionOutranksTheMachines(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	mine, err := s.RecordIdentity(ctx, "/corpus/0428_001.pdf",
		DocIdentity{Name: "The one Bert actually signed", Summary: "The executed counterpart, hand-checked.", Kind: "agreement"}, "carl")
	if err != nil {
		t.Fatal(err)
	}
	if !mine.ByPerson() || mine.Model != "carl" {
		t.Fatalf("recorded identity = %+v", mine)
	}
	machine := machineIdentity()
	if err := s.commitDoc("/corpus/0428_001.pdf", "0428_001.pdf", "text-overlap", "r",
		[]stagedFrag{{page: 1, ord: 0, text: "fresh"}}, nil, nil, nil, nil, &machine); err != nil {
		t.Fatal(err)
	}
	got, err := s.DocumentIdentity("/corpus/0428_001.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != mine.Name || !got.ByPerson() {
		t.Errorf("an ingest overwrote a person's caption: %+v", got)
	}
}

func TestIdentifyDocument_KeepsWhatIsRecordedUnlessForced(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	answer := `{"name":"A generated caption for the agreement","summary":"The purchase and sale agreement between Ardley and Brannock for North Northlea Road.","kind":"agreement",
		"content_tags":["purchase agreement","property transfer","escrow closing"],"role_tags":["reference"]}`
	c := &identityChatter{replies: []string{answer}}
	s.SetIdentifier(NewIdentifier(c, "m"))

	if _, err := s.IdentifyDocument(ctx, "/corpus/0428_001.pdf", false); err != nil {
		t.Fatal(err)
	}
	if c.calls != 1 {
		t.Fatalf("calls = %d, want 1", c.calls)
	}
	// Already captioned → no second model call.
	if _, err := s.IdentifyDocument(ctx, "/corpus/0428_001.pdf", false); !errors.Is(err, ErrIdentityKept) {
		t.Fatalf("err = %v, want ErrIdentityKept", err)
	}
	if c.calls != 1 {
		t.Errorf("calls = %d — a captioned document was re-read anyway", c.calls)
	}
	if _, err := s.IdentifyDocument(ctx, "/corpus/0428_001.pdf", true); err != nil {
		t.Fatal(err)
	}
	if c.calls != 2 {
		t.Errorf("calls = %d — --force did not re-read", c.calls)
	}
	// A person's caption is never regenerated, forced or not.
	if _, err := s.RecordIdentity(ctx, "/corpus/0428_001.pdf", DocIdentity{Name: "Mine"}, "carl"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IdentifyDocument(ctx, "/corpus/0428_001.pdf", true); !errors.Is(err, ErrIdentityKept) {
		t.Fatalf("--force overwrote a person's caption (err = %v)", err)
	}

	// And the model reads the DOCUMENT, not the caption of it.
	if strings.Contains(c.prompts[1], "NOT the document's own words") {
		t.Error("the re-read fed the previous caption back to the model")
	}
}

func TestDocumentsMissingIdentity(t *testing.T) {
	s := storeWithDoc(t)
	missing, err := s.DocumentsMissingIdentity()
	if err != nil || len(missing) != 1 {
		t.Fatalf("missing = %v, %v", missing, err)
	}
	if err := s.SetDocumentIdentity(context.Background(), "/corpus/0428_001.pdf", machineIdentity()); err != nil {
		t.Fatal(err)
	}
	missing, err = s.DocumentsMissingIdentity()
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing after captioning = %v, %v", missing, err)
	}
}

func TestPooledDoc_CarriesTheCaptionAndNotItsFragment(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	if err := s.SetDocumentIdentity(ctx, "/corpus/0428_001.pdf", machineIdentity()); err != nil {
		t.Fatal(err)
	}
	pooled, err := s.ExportDoc("/corpus/0428_001.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if pooled.Identity == nil || pooled.Identity.Kind != "agreement" {
		t.Fatalf("pooled identity = %+v", pooled.Identity)
	}
	for _, f := range pooled.Fragments {
		if strings.Contains(f.Text, "NOT the document's own words") {
			t.Fatal("the identity fragment was pooled as ordinary document text")
		}
	}

	// Replay into a second index: the caption comes back, once.
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.IngestPooled(ctx, "/corpus/0428_001.pdf", "0428_001.pdf", pooled, ""); err != nil {
		t.Fatal(err)
	}
	id, err := dst.DocumentIdentity("/corpus/0428_001.pdf")
	if err != nil || id.Name != machineIdentity().Name {
		t.Fatalf("identity did not survive the pool: %+v %v", id, err)
	}
	var n int
	if err := dst.db.QueryRow(`SELECT COUNT(*) FROM fragments WHERE origin=?`, fragOriginIdentity).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("identity fragments after reuse = %d, want 1", n)
	}
	c, err := dst.DocText("/corpus/0428_001.pdf", 0, 0, 0)
	if err != nil || strings.Contains(c.Text, "Form 21") {
		t.Errorf("pooled reuse put the caption into the document's text: %q", c.Text)
	}
}

// A caption is written from the reading IN FORCE, not from the machine's first
// attempt at it. Fragments deliberately keep the OCR text — citations index into
// them — so a corrected page lives only in page_readings, and anything asking
// what the document SAYS has to look there.
func TestIdentityText_PrefersTheCorrectedReading(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	const machineRead = "Record of survey certified by BRLICE LISSFR, certificate no. 2OO8O81O2O."
	const corrected = "Record of survey certified by Mara Dace, certificate number 20150311 0045."
	if err := s.Ingest(ctx, Document{Path: "/corpus/ros.pdf", Title: "ros.pdf",
		Fragments: []Fragment{
			{Page: 1, Ord: 0, Text: machineRead},
			{Page: 2, Ord: 0, Text: "Existing corners table."},
		}}); err != nil {
		t.Fatal(err)
	}

	// No ruling yet → the indexed text is what the document says.
	got, err := s.IdentityText(ctx, "/corpus/ros.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "BRLICE") {
		t.Fatalf("uncorrected document should read as indexed:\n%s", got)
	}

	if err := s.AddPageReading(ctx, PageReading{Doc: "/corpus/ros.pdf", Page: 1,
		Text: corrected, Source: "corrected", Note: "read at 150%", By: "carl"}); err != nil {
		t.Fatal(err)
	}
	got, err = s.IdentityText(ctx, "/corpus/ros.pdf")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "BRLICE") {
		t.Errorf("a caption would be written from the reading a person ruled wrong:\n%s", got)
	}
	if !strings.Contains(got, "Mara Dace") || !strings.Contains(got, "20150311 0045") {
		t.Errorf("the correction did not reach the text a caption is written from:\n%s", got)
	}
	// Pages nobody ruled on are unaffected.
	if !strings.Contains(got, "Existing corners table.") {
		t.Errorf("an uncorrected page was dropped:\n%s", got)
	}
	// And the FRAGMENTS still hold the machine's words — citations index into
	// them, so correcting a reading must not move them.
	c, err := s.DocText("/corpus/ros.pdf", 0, 0, 0)
	if err != nil || !strings.Contains(c.Text, "BRLICE") {
		t.Errorf("the correction rewrote the indexed text: %v\n%s", err, c.Text)
	}
}

// The vocabulary gained a term because a corpus said it was missing one: after
// the junk was excluded, 9% of captions still landed in "other", and every one
// of them was a working file — a timeline, a witness list, a call transcript, a
// packet assembled for counsel. Those are not an absence of a kind.
func TestNormalizeKind_NotesCoversWorkProduct(t *testing.T) {
	for _, in := range []string{"notes", "timeline", "transcript", "witness list", "packet", "worklist", "log"} {
		got, ok := NormalizeKind(in)
		if !ok || got != "legal:notes" {
			t.Errorf("NormalizeKind(%q) = %q,%v; want legal:notes", in, got, ok)
		}
	}
	for _, in := range []string{"invoice", "work order", "receipt", "mls listing", "statement"} {
		if got, ok := NormalizeKind(in); !ok || got != "legal:commercial" {
			t.Errorf("NormalizeKind(%q) = %q,%v; want legal:commercial", in, got, ok)
		}
	}
	// And it did not swallow the filed kinds it sits next to.
	for in, want := range map[string]string{"deed": "legal:deed", "letter": "legal:correspondence", "report": "legal:analysis"} {
		if got, _ := NormalizeKind(in); got != want {
			t.Errorf("NormalizeKind(%q) = %q; want %q", in, got, want)
		}
	}
}

// capChatter records the answer ceiling each ask was made under.
type capChatter struct {
	reply string
	caps  []int
}

func (c *capChatter) ChatStream(_ context.Context, _ []llm.Message, _ []llm.ToolDef,
	opts *llm.ChatOpts) (<-chan llm.StreamChunk, error) {
	max := 0
	if opts != nil {
		max = opts.MaxTokens
	}
	c.caps = append(c.caps, max)
	return streamReply(c.reply), nil
}

// The answer ceiling is not one number for every ask, and was.
//
// Identity and tags are three short fields, so 800 is right and generous. A type
// proposal writes a whole JSON Schema and an extraction fills one out — both as
// long as the corpus owner's schema, which raglit does not get to bound. Under
// one constant a proposal from three real documents came back cut off mid-JSON
// (`unexpected end of JSON input`), and every extraction in raglit was capped at
// a size a form with an array of observations exceeds routinely.
//
// The retry loop cannot rescue either: truncation is not repetition, so the
// sampler never changes and every attempt is cut off in the same place.
func TestAnswerCap_IsPerAskAndNotOneConstant(t *testing.T) {
	t.Run("identity keeps the short-answer cap", func(t *testing.T) {
		c := &capChatter{reply: `{"name":"A Deed","summary":"A statutory warranty deed dated 1994-03-02 conveying Lot 4 of the Brannock plat from A. Smith to B. Jones.","kind":"deed","content_tags":["lot 4","warranty deed","brannock plat"],"role_tags":["reference"]}`}
		if _, err := NewIdentifier(c, "m").Identify(context.Background(),
			IdentityAsk{Text: strings.Repeat("the document says something. ", 40)}); err != nil {
			t.Fatal(err)
		}
		if len(c.caps) != 1 || c.caps[0] != identityMaxTokens+identityReasoningBudget {
			t.Errorf("identity asked under %v, want [%d] (cap + reasoning budget)", c.caps, identityMaxTokens+identityReasoningBudget)
		}
	})

	t.Run("tags keep it too", func(t *testing.T) {
		c := &capChatter{reply: `{"content_tags":["lot 4","warranty deed","brannock plat"],"role_tags":["reference"]}`}
		if _, _, err := NewIdentifier(c, "m").IdentifyTags(context.Background(),
			IdentityAsk{Text: strings.Repeat("the document says something. ", 40)}); err != nil {
			t.Fatal(err)
		}
		if len(c.caps) != 1 || c.caps[0] != identityMaxTokens+identityReasoningBudget {
			t.Errorf("tags asked under %v, want [%d] (cap + reasoning budget)", c.caps, identityMaxTokens+identityReasoningBudget)
		}
	})

	t.Run("a type proposal gets room for a schema", func(t *testing.T) {
		s := storeWithDocs(t, 2)
		c := &capChatter{reply: `{"description":"a garage's repair order",` +
			`"prompt":"The RO number is top right.","schema":` + workOrderSchema + `}`}
		s.SetIdentifier(NewIdentifier(c, "m"))
		if _, err := s.ProposeDocType(context.Background(), "work order",
			[]string{"/corpus/scan_000.pdf"}); err != nil {
			t.Fatal(err)
		}
		if len(c.caps) != 1 || c.caps[0] != proposeMaxTokens+identityReasoningBudget {
			t.Errorf("the proposal asked under %v, want [%d] (cap + reasoning budget)", c.caps, proposeMaxTokens+identityReasoningBudget)
		}
	})

	t.Run("an extraction gets room for the record", func(t *testing.T) {
		c := &capChatter{reply: `{"order_number":"4471","customer":"A. Smith"}`}
		id := NewIdentifier(c, "m")
		dt := DocType{Name: "work order", Schema: json.RawMessage(workOrderSchema)}
		if _, err := id.ExtractFields(context.Background(),
			strings.Repeat("the work order says something. ", 40), dt, ""); err != nil {
			t.Fatal(err)
		}
		if len(c.caps) != 1 || c.caps[0] != fieldsMaxTokens+identityReasoningBudget {
			t.Errorf("the extraction asked under %v, want [%d] (cap + reasoning budget)", c.caps, fieldsMaxTokens+identityReasoningBudget)
		}
	})
}

// A cut-off answer must say WHICH ceiling it hit. The validator can only report
// that the arguments did not parse, which sends the reader after the model
// instead of after the cap.
func TestAnswerCutOff_NamesTheCapAndNotJustTheSymptom(t *testing.T) {
	// A reply that stops mid-object is what a truncated tool call looks like.
	c := &capChatter{reply: `{"name":"A Deed","summary":"a deed conv`}
	_, err := NewIdentifier(c, "m").Identify(context.Background(),
		IdentityAsk{Text: strings.Repeat("the document says something. ", 40)})
	if err == nil {
		t.Fatal("a truncated answer was accepted")
	}
	if !strings.Contains(err.Error(), "cut off") ||
		!strings.Contains(err.Error(), fmt.Sprint(identityMaxTokens)) {
		t.Errorf("the error does not name the cap: %v", err)
	}
}

func TestCopiesNameExample(t *testing.T) {
	cases := []struct {
		name, text string
		want       bool
	}{
		{"2022-05-27 Form 21 purchase and sale agreement, executed (Ardley/Brannock)", "STATUTORY WARRANTY DEED ... Harrow to Ingram", true},
		{"2022-05-27 Form 21 purchase and sale agreement (Ardley/Brannock)", "Buyer: J. Ardley. Seller: Brannock", false},
		{"2022-05-27 statutory warranty deed (Harrow to Ingram)", "STATUTORY WARRANTY DEED", false},
	}
	for _, c := range cases {
		if got := copiesNameExample(c.name, c.text); got != c.want {
			t.Errorf("copiesNameExample(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// A model that copies the prompt's example name is told so and asked again.
func TestIdentify_RejectsTheCopiedExampleName(t *testing.T) {
	const deedText = `STATUTORY WARRANTY DEED. The grantors, OSWIN P HARROW and MAREN
HARROW, for ten dollars and other valuable consideration, convey and warrant to
TESSA JUNE INGRAM the real estate in Example County, described as Lot
I of the survey recorded under auditor's file number 19990101.`
	tail := `"summary":"Statutory warranty deed from Oswin and Maren Harrow to Tessa June Ingram for Lot I in Example County.",
		  "kind":"deed","content_tags":["warranty deed","real estate transfer","property description"],"role_tags":["reference"]}`
	c := &identityChatter{replies: []string{
		`{"name":"2022-05-27 Form 21 purchase and sale agreement, executed (Ardley/Brannock)",` + tail,
		`{"name":"Statutory warranty deed (Harrow to Ingram)",` + tail,
	}}
	id, err := NewIdentifier(c, "test-model").Identify(context.Background(), IdentityAsk{Text: deedText})
	if err != nil {
		t.Fatal(err)
	}
	if id.Name != "Statutory warranty deed (Harrow to Ingram)" || c.calls != 2 {
		t.Errorf("name = %q after %d calls", id.Name, c.calls)
	}
}

// A caption taken from a Markdown heading loses its "#" marks.
func TestValidateIdentity_StripsHeadingMarks(t *testing.T) {
	d, err := validateIdentity(DocIdentity{Name: "## Intake checklist for new calls", Kind: "notes",
		Summary:     "A checklist of questions asked on a first call with a prospective client.",
		ContentTags: []string{"intake questions", "client screening", "call checklist"},
		RoleTags:    []string{"reference"}}, legalProfile)
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "Intake checklist for new calls" {
		t.Fatalf("name = %q", d.Name)
	}
}

func TestDocuments_CarriesCoverageMarksAndDocType(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	docPath := "/corpus/0428_001.pdf"

	// Before any identity, fields, or attestation: nothing is set.
	docs, err := s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 {
		t.Fatalf("docs = %d, want 1", len(docs))
	}
	d := docs[0]
	if d.Coverage.Captioned || d.Coverage.Tagged || d.Coverage.Typed || d.Coverage.Extracted || d.Coverage.Attested {
		t.Fatalf("fresh doc coverage = %+v, want all false", d.Coverage)
	}
	if d.GenDocType != "" {
		t.Fatalf("fresh doc gen_doc_type = %q, want empty", d.GenDocType)
	}

	// Set identity: caption + tags become visible.
	if err := s.SetDocumentIdentity(ctx, docPath, machineIdentity()); err != nil {
		t.Fatal(err)
	}
	docs, err = s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	d = docs[0]
	if !d.Coverage.Captioned {
		t.Error("after identity: Captioned = false, want true")
	}
	if !d.Coverage.Tagged {
		t.Error("after identity: Tagged = false, want true")
	}
	if d.Coverage.Typed {
		t.Error("after identity: Typed = true, want false (no doc type set)")
	}
	if d.Coverage.Extracted {
		t.Error("after identity: Extracted = true, want false")
	}
	if d.Coverage.Attested {
		t.Error("after identity: Attested = true, want false")
	}

	// Set fields: typed + extracted become visible, and gen_doc_type is populated.
	if err := s.SetDocumentFields(ctx, docPath, DocFields{
		Type:   "agreement",
		Fields: json.RawMessage(`{"parties": ["Ardley", "Brannock"]}`),
		Source: IdentityByMachine,
	}); err != nil {
		t.Fatal(err)
	}
	docs, err = s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	d = docs[0]
	if d.GenDocType != "agreement" {
		t.Fatalf("after fields: gen_doc_type = %q, want agreement", d.GenDocType)
	}
	if !d.Coverage.Typed {
		t.Error("after fields: Typed = false, want true")
	}
	if !d.Coverage.Extracted {
		t.Error("after fields: Extracted = false, want true")
	}

	// Put an attestation: attested becomes visible.
	if err := s.PutAttestations(docPath, []attest.Entry{{Kind: attest.Affirmed, Unit: "page 1"}}); err != nil {
		t.Fatal(err)
	}
	docs, err = s.Documents()
	if err != nil {
		t.Fatal(err)
	}
	d = docs[0]
	if !d.Coverage.Attested {
		t.Error("after attestation: Attested = false, want true")
	}
	// All five marks are now true.
	if !d.Coverage.Captioned || !d.Coverage.Tagged || !d.Coverage.Typed || !d.Coverage.Extracted || !d.Coverage.Attested {
		t.Fatalf("final coverage = %+v, want all true", d.Coverage)
	}
}

func questionIdentity(qs ...AnsweredQuestion) DocIdentity {
	d := machineIdentity()
	d.Questions = qs
	return d
}

func questionFragmentRows(t *testing.T, s *Store) []struct {
	Page, Ord int
	Text      string
} {
	t.Helper()
	rows, err := s.db.Query(`SELECT page, ord, text FROM fragments WHERE origin=? ORDER BY id`, fragOriginQuestion)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []struct {
		Page, Ord int
		Text      string
	}
	for rows.Next() {
		var r struct {
			Page, Ord int
			Text      string
		}
		if err := rows.Scan(&r.Page, &r.Ord, &r.Text); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestIdentityGeneratesQuestionFragments(t *testing.T) {
	answer := `{"name":"2021-05-25 Form 21 purchase and sale agreement (Ardley/Brannock)",
	  "summary":"The executed purchase and sale agreement for 1440 North Northlea Road between Ardley and Brannock.",
	  "kind":"agreement",
	  "content_tags":["purchase agreement","property transfer","escrow closing"],
	  "role_tags":["reference"],
	  "questions":[
	    {"question":"What sum does the buyer agree to purchase the parcel for?",
	     "refs":[{"page":1,"ord":0,"quote":"for the sum stated in Section 2"}]},
	    {"question":"When must the buyer close on the purchase?",
	     "refs":[{"page":1,"ord":0,"quote":"closing on or before July 1, 2021"}]},
	    {"question":"What does the escrow agent hold?",
	     "refs":[{"page":9,"ord":0,"quote":"the escrow agent holds the earnest money"}]}
	  ]}`
	c := &identityChatter{replies: []string{answer}}
	id, err := NewIdentifier(c, "test-model").Identify(context.Background(), IdentityAsk{Text: psaText})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.prompts[0], `"questions"`) {
		t.Error("the full identity ask does not ask for questions")
	}
	if len(id.Questions) != 3 {
		t.Fatalf("questions = %+v, want the three the model returned", id.Questions)
	}

	s := storeWithDoc(t)
	ctx := context.Background()
	if err := s.SetDocumentIdentity(ctx, "/corpus/0428_001.pdf", id); err != nil {
		t.Fatal(err)
	}
	rows := questionFragmentRows(t, s)
	if len(rows) != 2 {
		t.Fatalf("question fragments = %d, want 2 (the ref to a fragment that does not exist must drop its question): %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Page != 0 || r.Ord != 0 {
			t.Errorf("question fragment at page %d ord %d, want page 0 (no page of the document)", r.Page, r.Ord)
		}
		if !strings.Contains(r.Text, "NOT the document's own words") || !strings.HasSuffix(strings.TrimSpace(r.Text), "?") {
			t.Errorf("question fragment is not marked machine-written: %q", r.Text)
		}
		if strings.Contains(r.Text, "Section 2") || strings.Contains(r.Text, "July 1, 2021") {
			t.Errorf("a quoted ref leaked into the searchable text: %q", r.Text)
		}
	}
	hits, err := s.Search("When must the buyer close", 10)
	if err != nil {
		t.Fatal(err)
	}
	var sawQuestion bool
	for _, h := range hits {
		if h.Origin == fragOriginQuestion {
			sawQuestion = true
			if !h.IsDescription() {
				t.Error("a question hit does not read as a description")
			}
			if strings.Contains(h.Text, "When must the buyer close on the purchase?") {
				if len(h.Refs) != 1 || h.Refs[0] != (QuestionRef{Page: 1, Ord: 0, Quote: "closing on or before July 1, 2021"}) {
					t.Errorf("question hit Refs = %+v, want the validated ref stored on the fragment row", h.Refs)
				}
			}
		}
	}
	if !sawQuestion {
		t.Errorf("no question hit for a question-worded query: %+v", hits)
	}
	s2 := storeWithDoc(t)
	if err := s2.SetDocumentIdentity(ctx, "/corpus/0428_001.pdf", machineIdentity()); err != nil {
		t.Fatal(err)
	}
	if rows := questionFragmentRows(t, s2); len(rows) != 0 {
		t.Errorf("question fragments = %d, want 0 for an identity without questions", len(rows))
	}
}

func TestIdentityRegenerationReplacesQuestionFragments(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	path := "/corpus/0428_001.pdf"
	old := questionIdentity(AnsweredQuestion{
		Question: "What instrument is this?",
		Refs:     []QuestionRef{{Page: 1, Ord: 0, Quote: "PURCHASE AND SALE AGREEMENT"}},
	})
	if err := s.SetDocumentIdentity(ctx, path, old); err != nil {
		t.Fatal(err)
	}
	if rows := questionFragmentRows(t, s); len(rows) != 1 {
		t.Fatalf("first run: question fragments = %d, want 1", len(rows))
	}

	var docID int64
	if err := s.db.QueryRow(`SELECT id FROM documents WHERE path=?`, path).Scan(&docID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM fragments WHERE doc_id=? AND origin=''`, docID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO fragments(doc_id, page, ord, text, start_off, end_off, page_spans, origin)
		VALUES(?, 1, 0, 'A lease for the warehouse, rent due on the first of each month.', 0, 0, '', '')`, docID); err != nil {
		t.Fatal(err)
	}
	regenerated := questionIdentity(
		AnsweredQuestion{Question: "When is rent due under the lease?",
			Refs: []QuestionRef{{Page: 1, Ord: 0, Quote: "rent due on the first"}}},
		AnsweredQuestion{Question: "What instrument is this?",
			Refs: []QuestionRef{{Page: 1, Ord: 0, Quote: "PURCHASE AND SALE AGREEMENT"}}},
	)
	if err := s.SetDocumentIdentity(ctx, path, regenerated); err != nil {
		t.Fatal(err)
	}
	rows := questionFragmentRows(t, s)
	if len(rows) != 1 || !strings.Contains(rows[0].Text, "When is rent due under the lease?") {
		t.Fatalf("regeneration: question fragments = %+v, want only the lease question built from the current fragment", rows)
	}
}

func TestRecordIdentity_CorrectionAppendsCorrectedEntryKeyedOnOldUnitID(t *testing.T) {
	s := storeWithDoc(t)
	ctx := context.Background()
	const path = "/corpus/0428_001.pdf"
	const hash = "sha256:transcript-v1"

	machine := machineIdentity()
	machine.TextHash = hash
	if err := s.SetDocumentIdentity(ctx, path, machine); err != nil {
		t.Fatal(err)
	}
	oldUnit := CaptionUnitID(machine.Name, hash)

	const corrected = "The purchase and sale agreement, corrected by hand"
	if _, err := s.RecordIdentity(ctx, path, DocIdentity{Name: corrected}, "carl"); err != nil {
		t.Fatal(err)
	}
	// Display still shows the person's caption.
	got, err := s.DocumentIdentity(path)
	if err != nil || got.Name != corrected {
		t.Fatalf("identity = %+v, %v; want name %q", got, err, corrected)
	}
	rows, err := s.Attestations(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("attestations = %+v, want exactly one corrected entry", rows)
	}
	r := rows[0]
	if r.Doc != path || r.Seq != 1 || r.Unit != oldUnit || r.Kind != "corrected" ||
		r.Text != corrected || r.RuledBy != "carl" || r.Auth != "" {
		t.Errorf("entry = %+v, want doc=%q seq=1 unit=%q kind=corrected text=%q ruled_by=carl auth empty", r, path, oldUnit, corrected)
	}
	if _, err := time.Parse(time.RFC3339, r.RuledAt); err != nil {
		t.Errorf("ruled_at = %q, want RFC3339: %v", r.RuledAt, err)
	}

	// Same-name re-record: nothing changes to record.
	if _, err := s.RecordIdentity(ctx, path, DocIdentity{Name: corrected, Summary: "A new summary."}, "carl"); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.Attestations(path); err != nil || len(rows) != 1 {
		t.Fatalf("same-name re-record: attestations = %+v, %v; want still one entry", rows, err)
	}

	// A second correction appends after the first, keyed on the caption
	// it replaces — the person's first correction, not the machine's.
	const again = "Second correction, a second time"
	if _, err := s.RecordIdentity(ctx, path, DocIdentity{Name: again}, "carl"); err != nil {
		t.Fatal(err)
	}
	rows, err = s.Attestations(path)
	if err != nil || len(rows) != 2 {
		t.Fatalf("second correction: attestations = %+v, %v; want two entries", rows, err)
	}
	if rows[1].Seq != 2 || rows[1].Unit != CaptionUnitID(corrected, hash) || rows[1].Text != again {
		t.Errorf("second entry = %+v, want seq=2 unit keyed on %q text=%q", rows[1], corrected, again)
	}

	// A first caption has nothing to correct.
	fresh := storeWithDoc(t)
	if _, err := fresh.RecordIdentity(ctx, path, DocIdentity{Name: "First caption"}, "carl"); err != nil {
		t.Fatal(err)
	}
	if rows, err := fresh.Attestations(path); err != nil || len(rows) != 0 {
		t.Fatalf("first caption: attestations = %+v, %v; want none", rows, err)
	}
}
