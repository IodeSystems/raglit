package raglit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iodesystems/agentkit/agent"
	"github.com/iodesystems/agentkit/llm"
	"github.com/iodesystems/raglit/attest"
)

// Document identity — what a document IS, as opposed to what its file is called.
//
// A corpus is named by whatever produced its files: a scanner, a mail client, a
// download. Measured on a 406-document index, the names are not merely
// uninformative — one of them named a DIFFERENT document. A 30-page purchase and
// sale agreement at the centre of a live dispute was stored as
// "1440 North Northlea - Form 22J -Lead-Based Paint (1).pdf", and nothing in the
// index could have surfaced it: the title was the filename, the search text was
// the body, and no query for "purchase and sale agreement" ranks a file called
// "Lead-Based Paint". It was found by a person opening files one by one.
//
// So at the end of a read — the point where the whole transcript exists in one
// place and has cost nothing extra to obtain — the model is asked for three
// things: a caption a person would use, a few sentences on what the document
// covers, and a kind from a closed vocabulary. They are stored on `documents`
// and indexed as ONE fragment marked origin='identity', which is what fixes
// discovery: the summary says the words the body never says in a form BM25 can
// rank.
//
// Three rules hold this to a machine claim rather than a fact:
//
//   - The FILE IS NEVER RENAMED. The path is what fragments, page images, region
//     trees, readings, verdicts, the audit trail and every citation already
//     written into a legal packet join on. This is a display name and a search
//     target, nothing else.
//   - The generated text is MARKED, in the column and in the text itself, and
//     every path that reassembles a document filters it out. A hit on a summary
//     is a hit on a paraphrase.
//   - A person can overrule it, and their caption is not regenerated
//     (gen_source='person'). A generated caption presented as fact is how
//     "Lead-Based Paint" happens again in the other direction.

// DocIdentity is what a document is, in one record: the caption, the summary,
// the kind, and who said so.
type DocIdentity struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Kind    string `json:"kind"`
	// ContentTags are 3–5 short noun phrases describing what the document is
	// ABOUT (subject matter, entities, procedures). Open vocabulary but
	// constrained in shape; see validateIdentity.
	ContentTags []string `json:"content_tags,omitempty"`
	// RoleTags are 1–3 terms from identityRoleKinds describing what job the
	// document does in the corpus (documentation, reference, overview…).
	// Closed vocabulary so they stay groupable and filterable.
	RoleTags []string `json:"role_tags,omitempty"`
	// DocType is which of the INDEX's registered document types this resolved
	// as, empty for none. Its vocabulary is per-index and authored (doctype.go),
	// unlike Kind, which is raglit's and closed. A document that resolves as one
	// is asked to fill out that type's schema; most documents resolve as none,
	// and that is the normal case rather than a failure.
	DocType string `json:"doc_type,omitempty"`
	// Source is 'machine' (a model read the transcript) or 'person' (someone
	// corrected it). A person's identity is never overwritten by a re-run.
	Source string `json:"source,omitempty"`
	Model  string `json:"model,omitempty"`
	At     int64  `json:"at,omitempty"` // unix nanos
	// TextHash fingerprints the text this caption was written from, so a
	// transcript that changes underneath it can be detected. See
	// documents.gen_text_hash.
	TextHash string `json:"text_hash,omitempty"`
	// Questions are the questions this document answers, generated in the
	// same full identity ask as the caption (see AnsweredQuestion). Only a
	// full ask fills them; a tags-only job, a person's correction and a
	// supplied identity leave them nil, which writeIdentity reads as
	// "leave the question fragments already indexed alone". A full ask
	// that returns no questions field still clears them: questionsSet
	// records that the ask ran, so a regeneration that finds nothing to
	// ask replaces the old questions with none rather than keeping stale
	// ones.
	Questions []AnsweredQuestion `json:"questions,omitempty"`
	// questionsSet reports whether a full identity ask produced this
	// value (see Questions). Unexported: it is a fact about the ask, not
	// about the document.
	questionsSet bool
}

// AnsweredQuestion and QuestionRef are defined with the question
// attest producer (question_attest.go) and the fragments.refs column
// (store.go): the generation ask fills Question and Refs and leaves
// Answer to the producer, which rules on question+answer units.
//
// IdentityTextHash fingerprints the text a caption is written from. Content
// only — the same words in the same order hash the same however they were
// fragmented, so a re-fragmentation that changes no words does not read as a
// changed document.
func IdentityTextHash(text string) string {
	return HashHex([]byte(strings.Join(strings.Fields(text), " ")))
}

// Empty reports whether nothing has been established about this document.
func (d DocIdentity) Empty() bool {
	return strings.TrimSpace(d.Name) == "" && strings.TrimSpace(d.Summary) == ""
}

// ByPerson reports whether a person, not a model, is the author of this caption.
func (d DocIdentity) ByPerson() bool { return d.Source == IdentityByPerson }

const (
	// IdentityByMachine / IdentityByPerson are gen_source's two values.
	IdentityByMachine = "machine"
	IdentityByPerson  = "person"
	// IdentitySupplied is a caption the caller handed in with the document
	// (SupplyIdentity): the fold summary a session already wrote. Not a
	// ruling — a re-ingest that supplies another replaces it — and not owed
	// to the model, so no identity or tags job is queued for it.
	IdentitySupplied = "supplied"

	// fragOriginIdentity marks the one fragment per document that holds the
	// generated caption + summary. See the schema note on fragments.origin.
	fragOriginIdentity = "identity"
	// fragOriginQuestion is defined in store.go, with QuestionRef.
)

const (
	// identityMaxQuestions bounds the question list one identity ask may
	// return. A document answers many questions; indexing all of them is
	// a paraphrase farm, and the ones worth indexing are the ones a
	// searcher would actually ask.
	identityMaxQuestions = 8
	// identityMaxQuestionRefs bounds the references per question.
	identityMaxQuestionRefs = 4
	// identityMaxQuestionChars bounds one question to a question.
	identityMaxQuestionChars = 300
	// identityMaxQuoteChars bounds one quoted span to a justification —
	// one or two sentences, enough to verify, short enough to stay out
	// of the way.
	identityMaxQuoteChars = 400
)

// The kind vocabularies live in captionprofile.go, one closed list per
// profile. Closed because an open one produces forty spellings of "letter",
// and a kind nobody can group by is a kind nobody can filter on.
//
// "other" is the escape hatch and is meant to stay rare: a corpus where it is
// common is a corpus whose vocabulary is wrong, and the fix is to add a term —
// deliberately, once — not to let the model invent one per document. Two
// legal terms came that way: notes (a document somebody MADE about the matter:
// "other" was 9% of a real corpus, and every one was a working file) and
// commercial (invoices, work orders, listings, from the same corpus).

// identityKindAliases maps what a model actually returns onto the legal
// vocabulary (bare terms; legalProfile adds the "legal:" family). Everything is
// lowercased and trimmed before lookup.
var identityKindAliases = map[string]string{
	"letter":             "correspondence",
	"letters":            "correspondence",
	"email":              "correspondence",
	"e-mail":             "correspondence",
	"memo":               "correspondence",
	"memorandum":         "correspondence",
	"notice":             "correspondence",
	"contract":           "agreement",
	"lease":              "agreement",
	"purchase agreement": "agreement",
	"addendum":           "agreement",
	"amendment":          "agreement",
	"plat":               "survey",
	"map":                "survey",
	"record of survey":   "survey",
	"title":              "deed",
	"conveyance":         "deed",
	"easement":           "deed",
	"pleading":           "court filing",
	"motion":             "court filing",
	"complaint":          "court filing",
	"petition":           "court filing",
	"declaration":        "court filing",
	"order":              "court filing",
	"filing":             "court filing",
	"certificate":        "certification",
	"affidavit":          "certification",
	"permit":             "certification",
	"report":             "analysis",
	"assessment":         "analysis",
	"inspection":         "analysis",
	"study":              "analysis",
	"timeline":           "notes",
	"transcript":         "notes",
	"call transcript":    "notes",
	"summary":            "notes",
	"worklist":           "notes",
	"checklist":          "notes",
	"packet":             "notes",
	"witness list":       "notes",
	"working document":   "notes",
	"work product":       "notes",
	"log":                "notes",
	"invoice":            "commercial",
	"receipt":            "commercial",
	"bill":               "commercial",
	"statement":          "commercial",
	"work order":         "commercial",
	"estimate":           "commercial",
	"quote":              "commercial",
	"listing":            "commercial",
	"mls listing":        "commercial",
	"advertisement":      "commercial",
}

// NormalizeKind maps a kind onto the vocabularies — any profile's, since a
// person may file a document under any family — returning ok=false when no
// profile knows it. A bare legal term ("deed") is what was stored before kinds
// had families, and still maps.
func NormalizeKind(s string) (string, bool) { return NormalizeAnyKind(s) }

// IdentityKinds is every vocabulary, for a help string or a UI filter.
func IdentityKinds() []string { return allKindNames() }

// identityRoleKinds is the CLOSED vocabulary for role tags: what job a document
// does in the corpus. Closed for the same reason kind is — an open one produces
// forty spellings of "documentation", and a role nobody can group by is a role
// nobody can filter on. A document gets 1–3 of these (see validateIdentity).
var identityRoleKinds = []string{
	"documentation",  // explains how something works; meant to be read
	"reference",      // looked up for a fact, not read through
	"overview",       // orienting summary of a larger body of work
	"specification",  // prescribes what something should be or do
	"guide",          // step-by-step instructions for doing something
	"changelog",      // records what changed and when
	"notes",          // working notes, scratch, intermediate thinking
	"report",         // findings from an investigation or measurement
	"data",           // tabular or structured data, not prose about it
	"implementation", // code that does the work, as opposed to prose about it
	"other",          // none of the above genuinely fits
}

// identityRoleAliases maps common model spellings onto the vocabulary.
var identityRoleAliases = map[string]string{
	"doc":           "documentation",
	"docs":          "documentation",
	"manual":        "documentation",
	"handbook":      "documentation",
	"wiki":          "documentation",
	"readme":        "documentation",
	"ref":           "reference",
	"lookup":        "reference",
	"cheat sheet":   "reference",
	"overview doc":  "overview",
	"summary":       "overview",
	"introduction":  "overview",
	"intro":         "overview",
	"spec":          "specification",
	"requirements":  "specification",
	"tutorial":      "guide",
	"how-to":        "guide",
	"howto":         "guide",
	"walkthrough":   "guide",
	"changelog":     "changelog",
	"release notes": "changelog",
	"scratch":       "notes",
	"draft":         "notes",
	"meeting notes": "notes",
	"minutes":       "notes",
	"csv":           "data",
	"spreadsheet":   "data",
	"dataset":       "data",
}

// NormalizeRole maps a model's role tag onto identityRoleKinds, returning
// ok=false when it is not a term this vocabulary knows.
func NormalizeRole(s string) (string, bool) {
	r := strings.ToLower(strings.TrimSpace(s))
	r = strings.Trim(r, ".")
	if r == "" {
		return "", false
	}
	for _, want := range identityRoleKinds {
		if r == want {
			return want, true
		}
	}
	if alias, ok := identityRoleAliases[r]; ok {
		return alias, true
	}
	return "", false
}

// IdentityRoleKinds is the vocabulary, for a help string or a UI filter.
func IdentityRoleKinds() []string { return append([]string(nil), identityRoleKinds...) }

// Identifier asks a model what a document is. One call per document, on the
// assembled transcript rather than per page — cheap next to the OCR that
// produced the transcript.
type Identifier struct {
	Client Chatter
	// Model is recorded on the document, so a caption can be told from one a
	// different model wrote (and from a person's).
	Model      string
	MaxRetries int // JSON fix-loop attempts after the first try (default 2)

	validator *agent.SchemaValidator
	// byFamily validates a full identity answer, per profile: the kind enum is
	// the profile's.
	byFamily map[string]*agent.SchemaValidator
	// maxTokens caps THIS Identifier's answer; 0 means identityMaxTokens.
	// Per-ask rather than a constant because two asks emit an answer whose size
	// is the corpus owner's and not raglit's — see identityMaxTokens.
	maxTokens int
}

// newValidator builds a validator over one tool def — the per-call form, for an
// ask whose schema is not known until the call (a document type's fields, a
// type proposal, an identity whose doc_type enum is this index's types).
func newValidator(tds ...llm.ToolDef) *agent.SchemaValidator {
	return agent.NewSchemaValidator(tds)
}

// NewIdentifier builds an Identifier over a chat client (an *llm.Client).
func NewIdentifier(c Chatter, model string) *Identifier {
	return &Identifier{
		Client:     c,
		Model:      model,
		MaxRetries: 2,
		validator:  agent.NewSchemaValidator([]llm.ToolDef{identityTagsToolDef()}),
		byFamily:   profileValidators(),
	}
}

func profileValidators() map[string]*agent.SchemaValidator {
	m := map[string]*agent.SchemaValidator{}
	for _, p := range captionProfiles {
		m[p.Family] = agent.NewSchemaValidator([]llm.ToolDef{identityToolDef(p)})
	}
	return m
}

// identityToolDef is the schema the answer is validated against, with the
// profile's kinds as the enum.
func identityToolDef(prof *captionProfile) llm.ToolDef {
	var td llm.ToolDef
	td.Type = "function"
	td.Function.Name = "emit_identity"
	td.Function.Description = "Emit what this document is: a caption, a summary, and its kind."
	td.Function.Parameters = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":         map[string]any{"type": "string"},
			"summary":      map[string]any{"type": "string"},
			"kind":         map[string]any{"type": "string", "enum": prof.kindNames()},
			"content_tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 3, "maxItems": 5},
			"role_tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": identityRoleKinds}, "minItems": 1, "maxItems": 3},
			"questions": map[string]any{
				"type": "array", "maxItems": identityMaxQuestions,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"question": map[string]any{"type": "string"},
						"refs": map[string]any{
							"type": "array", "minItems": 1, "maxItems": identityMaxQuestionRefs,
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"page":  map[string]any{"type": "integer"},
									"ord":   map[string]any{"type": "integer"},
									"quote": map[string]any{"type": "string"},
								},
								"required": []string{"page", "ord", "quote"},
							},
						},
					},
					"required": []string{"question", "refs"},
				},
			},
		},
		"required": []string{"name", "summary", "kind", "content_tags", "role_tags"},
	}
	return td
}

// identityTagsToolDef is the schema for the TAGS-ONLY ask (IdentifyTags). The
// same two fields, without the caption a backfill must not touch.
func identityTagsToolDef() llm.ToolDef {
	var td llm.ToolDef
	td.Type = "function"
	td.Function.Name = "emit_tags"
	td.Function.Description = "Emit what this document is about, and what job it does in the corpus."
	td.Function.Parameters = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"content_tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 3, "maxItems": 5},
			"role_tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": identityRoleKinds}, "minItems": 1, "maxItems": 3},
		},
		"required": []string{"content_tags", "role_tags"},
	}
	return td
}

const (
	// identityHeadChars / identityTailChars bound what one identity call sends.
	//
	// An instrument says what it is at the top — the caption, the parties, the
	// date, the recording stamp — and how it ends matters for a document that is
	// several things stapled together (a permit followed by an escrow letter).
	// The middle is where the length is and adds least, so a long document sends
	// its head and its tail with the gap marked rather than paying to send
	// thirty pages of legal description.
	identityHeadChars = 12000
	identityTailChars = 4000

	// identityMaxTokens caps the answer to the IDENTITY and TAGS asks. Unlike
	// transcription those are not a re-emission of the input — they are three
	// short fields — so the cap is a constant, and anything past it is not a
	// caption any more.
	//
	// It is NOT the cap for every ask, and was, which is how a schema proposal
	// came back cut off mid-JSON. Two asks emit an answer whose size is the
	// CORPUS OWNER's and not raglit's: a type proposal writes a whole schema,
	// and an extraction fills one out. Neither is bounded by anything raglit
	// knows, so each carries its own cap below and sets Identifier.maxTokens.
	identityMaxTokens = 800

	// identityReasoningBudget bounds a reasoning model's thinking before the
	// answer (askWith). Enough for a long file; the answer still gets its own cap.
	identityReasoningBudget = 1500

	// proposeMaxTokens caps a type proposal: a description, the reading
	// instructions, and a JSON Schema over however many fields the examples
	// turn out to have.
	proposeMaxTokens = 4000

	// fieldsMaxTokens caps an extraction. The record is as long as the schema
	// somebody registered — a form with an array of observations, each a
	// paragraph, is the case this exists for.
	fieldsMaxTokens = 8000

	// identityMaxNameChars is the longest caption worth storing. A name is a
	// caption for a list, not an abstract; past this the model has written a
	// second summary into the name field.
	identityMaxNameChars = 200
	// identityMaxSummaryChars bounds the summary at roughly a long paragraph.
	identityMaxSummaryChars = 2500
	// identityMinSummaryChars rejects "A legal document." — an answer that
	// distinguishes nothing is worse than none, because it looks like work.
	identityMinSummaryChars = 40
	// identityMinTextChars is the shortest transcript worth captioning. Below it
	// there is nothing to read and the model would be inventing.
	identityMinTextChars = 200
)

// ErrIdentityTooShort reports a document with too little text to identify.
type ErrIdentityTooShort struct{ Chars int }

func (e *ErrIdentityTooShort) Error() string {
	return fmt.Sprintf("no transcript to read (%d characters) — a caption is downstream of the text; re-read the document first (raglit reread, or ingest --fresh)", e.Chars)
}

// Identify reads a document's assembled text and returns what it is.
//
// The FILENAME IS DELIBERATELY NOT PASSED. This exists because filenames lie,
// and a model given "Lead-Based Paint (1).pdf" alongside a purchase and sale
// agreement will hedge toward the name it was handed — which reproduces exactly
// the failure the caption is supposed to catch. The document says what it is.
//
// Returns an error rather than a fallback. A document with no caption is a
// document a person can still find by its filename; a document with a WRONG
// caption is one whose list entry now lies with a machine's confidence. There is
// no degraded answer worth storing here.
// tagContext is the index's established tag vocabulary — see Store.TagContext.
// It is a PARAMETER rather than a field because one *Identifier is shared by
// every index in a registry and by every slot of the captioning queue: a field
// would be a data race, and would carry one index's vocabulary into the next.
func (id *Identifier) Identify(ctx context.Context, ask IdentityAsk) (DocIdentity, error) {
	if n := contentChars(ask.Text); n < identityMinTextChars {
		return DocIdentity{}, &ErrIdentityTooShort{Chars: n}
	}
	names := typeNames(ask.DocTypes)
	prof := ask.profile()
	validator := id.byFamily[prof.Family]
	if validator == nil { // an Identifier built as a literal, not by NewIdentifier
		validator = newValidator(identityToolDef(prof))
	}
	if len(names) > 0 {
		// The doc_type enum is THIS index's vocabulary, so the schema is not
		// known until the call. Built per ask rather than per Identifier for the
		// same reason the tag context is a parameter: one *Identifier serves
		// every index in a registry.
		validator = newValidator(identityToolDefWithTypes(prof, names))
	}
	var got DocIdentity
	err := id.askWith(ctx, validator, ask.prompt(), "emit_identity", identityJSONShape,
		func(js string) error {
			var d DocIdentity
			if err := json.Unmarshal([]byte(js), &d); err != nil {
				return fmt.Errorf("unparseable: %v", err)
			}
			d, err := validateIdentity(d, prof)
			if err != nil {
				return err
			}
			if prof.copiesExample(d.Name, ask.Text) {
				return errors.New(prof.CopiedMsg)
			}
			if d.DocType, err = normalizeDocType(d.DocType, names); err != nil {
				return err
			}
			// This was a full ask, so the question list is this ask's to
			// decide — including deciding it empty. Without the flag, an
			// answer that omits "questions" would be indistinguishable
			// from a tags-only write and old question fragments would
			// survive a regeneration that found nothing to ask.
			d.questionsSet = true
			got = d
			return nil
		})
	if err != nil {
		return DocIdentity{}, fmt.Errorf("identity: %w", err)
	}
	got.Source = IdentityByMachine
	got.Model = id.Model
	got.At = time.Now().UnixNano()
	return got, nil
}

// IdentityAsk is everything one identity call needs to know that is not the
// prompt: the document, and the three things about the INDEX that shape the
// answer.
//
// A struct rather than four parameters, and a parameter rather than fields on
// the Identifier, because one *Identifier is shared by every index in a
// registry and by every slot of the captioning queue — state there is a data
// race and carries one index's context into the next.
type IdentityAsk struct {
	// Text is the document's own words, as indexed.
	Text string
	// TagContext is the index's established tag vocabulary (Store.TagContext),
	// so new tags align with terms the corpus already uses.
	TagContext string
	// IndexHint is what the corpus owner says about reading this collection
	// (Store.IndexHint).
	IndexHint string
	// DocTypes are the index's registered document types, which the answer may
	// choose one of. Empty → the doc_type field is not asked for at all, which
	// is right for an index that has registered none.
	DocTypes []DocType
	// Path is the document's path, which picks the caption profile and, for a
	// profile that shows it, is quoted in the prompt.
	Path string
	// Profile is the caption rules (profileFor); nil means legal.
	Profile *captionProfile
}

func (a IdentityAsk) profile() *captionProfile {
	if a.Profile == nil {
		return legalProfile
	}
	return a.Profile
}

func (a IdentityAsk) prompt() string {
	prof := a.profile()
	p := identityPromptFor(prof) + docTypeBlock(a.DocTypes) + tagContextBlock(a.TagContext) +
		HintBlock(a.IndexHint)
	return p + documentBlock(prof, a.Path) + identityExcerpt(a.Text)
}

// documentBlock heads the document in a prompt: its path, when the profile
// says the path is part of what the file is.
func documentBlock(prof *captionProfile, path string) string {
	if prof.ShowPath && path != "" {
		return "\n\nFILE PATH: " + pathForPrompt(path) + "\n\nFILE:\n"
	}
	return "\n\nDOCUMENT:\n"
}

func typeNames(types []DocType) []string {
	out := make([]string, 0, len(types))
	for _, t := range types {
		if n := NormalizeTypeName(t.Name); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// identityToolDefWithTypes is the identity schema with this index's document
// types as the doc_type enum. Not required — most documents are not forms, and
// a required enum with no "none" member is an instruction to pick one anyway.
func identityToolDefWithTypes(prof *captionProfile, names []string) llm.ToolDef {
	td := identityToolDef(prof)
	params, _ := td.Function.Parameters.(map[string]any)
	props, _ := params["properties"].(map[string]any)
	props["doc_type"] = map[string]any{
		"type": "string",
		"enum": append(append([]string{}, names...), ""),
	}
	return td
}

// docTypeBlock names the registered types for the prompt, with the one line
// each that says how to recognise one.
func docTypeBlock(types []DocType) string {
	if len(types) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n- \"doc_type\": if this document is one of the following, name it" +
		" EXACTLY as written here. If it is not clearly one of them, use \"\" —" +
		" most documents are not, and a wrong type produces a filled-in form of" +
		" guesses:\n")
	for _, t := range types {
		fmt.Fprintf(&b, "    %s", NormalizeTypeName(t.Name))
		if d := strings.TrimSpace(t.Description); d != "" {
			b.WriteString(" — " + oneLineTag(d))
		}
		if rf := t.RequiredFields(); len(rf) > 0 {
			b.WriteString(" [required: " + strings.Join(rf, ", ") + "]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// normalizeDocType holds the answer to the index's registered names. An
// unregistered one is REFUSED rather than recorded: it would resolve to no
// schema, so a document carrying it is a document that claims a type nothing
// can extract.
func normalizeDocType(got string, names []string) (string, error) {
	got = NormalizeTypeName(got)
	if got == "" || len(names) == 0 {
		return "", nil
	}
	for _, n := range names {
		if got == n {
			return n, nil
		}
	}
	return "", fmt.Errorf("\"doc_type\" must be \"\" or exactly one of: %s", strings.Join(names, ", "))
}

// IdentifyTags asks for TAGS ALONE, leaving a caption that already exists
// alone with it. The backfill for a corpus captioned before tags existed: the
// full identity would rewrite hundreds of names that are already right (and a
// person's, which must never be regenerated), for the sake of two columns.
//
// Returns the content and role tags. Source/Model/At are the CALLER's to
// merge, because what is being written is part of an identity somebody else
// already authored.
func (id *Identifier) IdentifyTags(ctx context.Context, ask IdentityAsk) (content, roles []string, err error) {
	if n := contentChars(ask.Text); n < identityMinTextChars {
		return nil, nil, &ErrIdentityTooShort{Chars: n}
	}
	prof := ask.profile()
	prompt := identityTagsPromptFor(prof) + tagContextBlock(ask.TagContext) + HintBlock(ask.IndexHint) +
		documentBlock(prof, ask.Path) + identityExcerpt(ask.Text)
	err = id.ask(ctx, prompt, "emit_tags", identityTagsJSONShape, func(js string) error {
		var d DocIdentity
		if uerr := json.Unmarshal([]byte(js), &d); uerr != nil {
			return fmt.Errorf("unparseable: %v", uerr)
		}
		c, r, verr := validateTags(d.ContentTags, d.RoleTags)
		if verr != nil {
			return verr
		}
		content, roles = c, r
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("identity tags: %w", err)
	}
	return content, roles, nil
}

// tagContextBlock renders the index's established vocabulary for a prompt.
func tagContextBlock(tagContext string) string {
	if strings.TrimSpace(tagContext) == "" {
		return ""
	}
	return "\n\nExisting tags in this index (reuse these terms when they fit):\n" + tagContext
}

// ask runs one bounded question with its JSON fix loop: schema-validate the
// answer, hand it to accept for the checks a schema cannot express, and quote
// the failure back with the shape on a retry.
//
// Shared by both asks. The loop is the part that is easy to get subtly wrong —
// a cut-off answer needs a different sampler, a wrong answer needs the reason
// quoted back — and having it once is what keeps the tags ask from being a
// worse version of it.
func (id *Identifier) ask(ctx context.Context, prompt, tool, shape string, accept func(js string) error) error {
	return id.askWith(ctx, id.validator, prompt, tool, shape, accept)
}

// answerCap is how many tokens THIS ask may spend on its answer. See
// identityMaxTokens for why this is not one number for every ask.
func (id *Identifier) answerCap() int {
	if id.maxTokens > 0 {
		return id.maxTokens
	}
	return identityMaxTokens
}

func (id *Identifier) askWith(ctx context.Context, validator *agent.SchemaValidator,
	prompt, tool, shape string, accept func(js string) error) error {
	msgs := []llm.Message{{Role: "user", Parts: []llm.ContentPart{llm.TextPart(prompt)}}}
	// A reasoning model spends tokens BEFORE it answers, from the same cap. On a
	// long file Qwen3 reasoned through all 800 and stopped ("length") with no
	// answer at all, which read back as "missing required field(s)". So the
	// reasoning gets its own bounded budget, told to answer at the cut, and the
	// cap is the answer's plus that budget. A model that does not reason spends
	// none of it.
	budget := identityReasoningBudget
	opts := &llm.ChatOpts{
		MaxTokens:              id.answerCap() + budget,
		ReasoningBudgetTokens:  &budget,
		ReasoningBudgetMessage: "Stop reasoning now and output only the JSON object.",
	}
	var lastErr error
	for attempt := 0; attempt <= id.MaxRetries; attempt++ {
		out, rep, err := collectStream(ctx, id.Client, msgs, opts)
		if err != nil {
			return err
		}
		if rep != nil {
			// Three short fields cannot legitimately collapse into repetition, so
			// the answer is junk. Say what happened and change the sampler, the
			// same way the segmenter does — at temperature 0 an unchanged retry
			// reproduces the loop token for token.
			lastErr = fmt.Errorf("you %s", rep)
			opts = loopBreakSampling(opts)
			msgs = append(msgs,
				llm.Message{Role: "assistant", Content: excerptForRetry(out)},
				llm.Message{Role: "user", Content: fmt.Sprintf(
					"Your answer was cut off: %v. Answer once, briefly, and output ONLY the JSON object %s.",
					lastErr, shape)})
			continue
		}
		js := extractJSON(out)
		if lastErr = validator.ValidateArgs(tool, js); lastErr == nil {
			if lastErr = accept(js); lastErr == nil {
				return nil
			}
		}
		msgs = append(msgs,
			llm.Message{Role: "assistant", Content: excerptForRetry(out)},
			llm.Message{Role: "user", Content: fmt.Sprintf(
				"That was not valid: %v. Output ONLY the JSON object %s.", lastErr, shape)})
	}
	return id.explainCap(lastErr)
}

// explainCap names the cause when an answer ended mid-JSON.
//
// The validator can only report that the arguments did not parse, which is the
// SYMPTOM. A JSON object that stops in the middle stopped because the answer ran
// out of room, and the reader needs to be told which ceiling it hit — otherwise
// the message reads as a broken model and the fix (a smaller ask, or a bigger
// cap for this kind of ask) is invisible. `indextext.go` records the segmenter
// learning this the slow way.
//
// The retry loop cannot recover it on its own: truncation is not repetition, so
// the sampler change never fires and every attempt is cut off at the same place.
func (id *Identifier) explainCap(err error) error {
	if err == nil || !strings.Contains(err.Error(), "unexpected end of JSON input") {
		return err
	}
	return fmt.Errorf("%w — the answer was cut off at the %d-token cap, so it is not the model that is wrong: this ask is too big for its ceiling",
		err, id.answerCap())
}

// identityJSONShape is the shape quoted back at the model on a retry.
const identityJSONShape = `{"name":"...","summary":"...","kind":"...","content_tags":["..."],"role_tags":["..."],"questions":[{"question":"...","refs":[{"page":1,"ord":0,"quote":"..."}]}]}`

// identityTagsJSONShape is the same, for the tags-only ask.
const identityTagsJSONShape = `{"content_tags":["..."],"role_tags":["..."]}`

// identityTagsPromptFor is the tags-only ask. It shares the field
// descriptions with identityPromptFor rather than restating them, because two
// prompts that drift produce two vocabularies — which is the exact failure
// tags exist to avoid, one level up.
func identityTagsPromptFor(prof *captionProfile) string {
	return prof.Framing + ` It is already catalogued and has a caption; do not
write another one. Read it and output ONLY a JSON object:
` + identityTagsJSONShape + `

` + tagFieldsFor(prof) + `

Describe only what it says. Do not infer a subject it does not state.`
}

func tagFieldsFor(prof *captionProfile) string {
	return strings.Replace(identityTagFields, "{{TAG_EXAMPLES}}", prof.TagExamples, 1)
}

// identityTagFields describes the two tag fields, for both prompts that ask for
// them. One text, so the two asks cannot describe the same field differently.
const identityTagFields = `- "content_tags": 3 to 5 short noun phrases (1–3 words each, lowercase) naming
  what the document is ABOUT — its subject matter, the entities or procedures it
  concerns. Not the document type, and not a summary of its content. Examples:
  {{TAG_EXAMPLES}}. No commas inside
  a tag. Reuse terms from the existing tag list below when they fit; do not
  invent a new spelling for a concept already tagged.
- "role_tags": 1 to 3 of the following, naming what job this document does in
  the corpus:
    documentation — explains how something works; meant to be read
    reference     — looked up for a fact, not read through
    overview      — orienting summary of a larger body of work
    specification — prescribes what something should be or do
    guide         — step-by-step instructions for doing something
    changelog     — records what changed and when
    notes         — working notes, scratch, intermediate thinking
    report        — findings from an investigation or measurement
    data          — tabular or structured data, not prose about it
    implementation — code that does the work, as opposed to prose about it
    other         — none of the above genuinely fits`

// identityNameExample is the prompt's example of a name, and
// identityExampleParties the words in it that belong to no other document.
//
// A model given little text copies the example: 68 of 657 documents on one
// corpus were captioned "<date> Form 21 purchase and sale agreement, executed
// (Ardley/Brannock)" — a deed among them, whose own summary said "Statutory
// Warranty Deed". The name is the first thing a list shows, so a copied example
// is a wrong title on every row it lands on. copiesNameExample catches it.
const identityNameExample = "2021-05-25 Form 21 purchase and sale agreement, executed (Ardley/Brannock)"

var identityExampleParties = []string{"ardley", "brannock"}

// copiesNameExample reports whether name carries any profile's example words
// while the document's own text names none of them — an example copied, not
// this document described. Every profile, because a backlog caption may have
// been written under any of them.
func copiesNameExample(name, text string) bool {
	for _, p := range captionProfiles {
		if p.copiesExample(name, text) {
			return true
		}
	}
	return false
}

// identityPromptFor asks for the fields, in the profile's terms. It names the
// vocabulary inline because a model cannot pick from a list it was not shown,
// and the fix loop should be for genuine failures rather than for a term nobody
// mentioned.
func identityPromptFor(prof *captionProfile) string {
	return prof.Framing + ` Read it and output ONLY a JSON object:
` + identityJSONShape + `

- "name": ` + prof.NameRule + ` Example: "` + prof.NameExample + `". The example
  is the SHAPE only — never reuse its words or names. Use its own dates and
  names; if it does not state one, leave it out rather than guessing.
- "summary": ` + prof.SummaryRule + `
- "kind": exactly one of the following. Choose by what it IS, not by what it is
  about:
` + prof.kindBlock() + `

` + tagFieldsFor(prof) + `

- "questions": 1 to 8 questions this document ANSWERS, each derived from
  the document itself — never a question it merely raises, and never one
  the answer to would need another document. Each question carries 1 to
  4 "refs" into the document: "page" and "ord" of a fragment that
  answers it, and a "quote" copied verbatim (one or two sentences) from
  that fragment so the reference can be checked. A question with no
  fragment that answers it does not belong in the list.
  The questions are regenerated from the document on every run, so ask
  only what the document in front of you answers.

Describe only what it says. Do not infer a purpose it does not state, and do
not carry over an assumption from how it is titled.`
}

// identityExcerpt bounds one call's input: the head, and the tail when the
// document is long enough that they differ, with the gap MARKED so the model
// does not read across a cut as if it were continuous prose.
func identityExcerpt(text string) string {
	if len(text) <= identityHeadChars+identityTailChars {
		return text
	}
	head := text[:cutAtBoundary(text, identityHeadChars)]
	tailStart := len(text) - identityTailChars
	if r := cutAtBoundary(text[tailStart:], 200); r > 0 {
		tailStart += r
	}
	return head + "\n\n[…the middle of this document is not shown…]\n\n" + text[tailStart:]
}

// validateIdentity enforces what the schema cannot: a caption that is a caption,
// a summary that says something, and a kind from the vocabulary. The returned
// error is phrased as an instruction, because it goes straight back to the model.
func validateIdentity(d DocIdentity, prof *captionProfile) (DocIdentity, error) {
	d.Name = strings.Join(strings.Fields(strings.TrimSpace(d.Name)), " ")
	// A Markdown file's first heading is a fair caption, minus its "#" marks.
	d.Name = strings.TrimSpace(strings.TrimLeft(d.Name, "#"))
	d.Summary = strings.TrimSpace(d.Summary)
	if d.Name == "" {
		return d, fmt.Errorf("\"name\" was empty")
	}
	if len(d.Name) > identityMaxNameChars {
		return d, fmt.Errorf("\"name\" is %d characters — it is a caption for a list, keep it under %d",
			len(d.Name), identityMaxNameChars)
	}
	if len(d.Summary) < identityMinSummaryChars {
		return d, errors.New(prof.ThinSummaryMsg)
	}
	if len(d.Summary) > identityMaxSummaryChars {
		return d, fmt.Errorf("\"summary\" is %d characters — keep it under %d",
			len(d.Summary), identityMaxSummaryChars)
	}
	kind, ok := prof.normalize(d.Kind)
	if !ok {
		return d, fmt.Errorf("\"kind\" must be exactly one of: %s", strings.Join(prof.kindNames(), ", "))
	}
	d.Kind = kind
	ct, rt, err := validateTags(d.ContentTags, d.RoleTags)
	if err != nil {
		return d, err
	}
	d.ContentTags, d.RoleTags = ct, rt
	if d.Questions, err = validateQuestions(d.Questions); err != nil {
		return d, err
	}
	return d, nil
}

// validateQuestions enforces the shape the schema cannot: a question is a
// question (ends in "?"), is not a summary wearing a question mark, and
// carries at least one reference with a quoted span. Whether a reference
// actually lands on a current fragment of the document is writeIdentity's
// check, the one point that can see the fragments — a reference that does
// not resolve drops its question there, never a freestanding one.
func validateQuestions(qs []AnsweredQuestion) ([]AnsweredQuestion, error) {
	if qs == nil {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []AnsweredQuestion
	for _, q := range qs {
		q.Question = strings.Join(strings.Fields(strings.TrimSpace(q.Question)), " ")
		if q.Question == "" || len(q.Question) > identityMaxQuestionChars || !strings.HasSuffix(q.Question, "?") {
			return nil, fmt.Errorf("\"questions\" entries must be questions ending in \"?\", under %d characters; got %q",
				identityMaxQuestionChars, q.Question)
		}
		if seen[strings.ToLower(q.Question)] {
			continue
		}
		var refs []QuestionRef
		seenRef := map[QuestionRef]bool{}
		for _, r := range q.Refs {
			r.Quote = strings.Join(strings.Fields(strings.TrimSpace(r.Quote)), " ")
			if r.Page < 0 || r.Ord < 0 || r.Quote == "" || len(r.Quote) > identityMaxQuoteChars {
				return nil, fmt.Errorf("\"questions\" refs need page and ord and a quoted span under %d characters; got %+v",
					identityMaxQuoteChars, r)
			}
			if !seenRef[r] {
				seenRef[r] = true
				refs = append(refs, r)
			}
			if len(refs) >= identityMaxQuestionRefs {
				break
			}
		}
		if len(refs) == 0 {
			return nil, fmt.Errorf("\"questions\" entry %q has no usable ref — a question is derived from a fragment that answers it", q.Question)
		}
		seen[strings.ToLower(q.Question)] = true
		out = append(out, AnsweredQuestion{Question: q.Question, Answer: strings.TrimSpace(q.Answer), Refs: refs})
		if len(out) >= identityMaxQuestions {
			break
		}
	}
	return out, nil
}

// validateTags enforces the tag shapes: 3–5 short content phrases, 1–3 roles
// from the closed vocabulary. Shared by the full ask and the tags-only one.
func validateTags(content, roles []string) ([]string, []string, error) {
	var ct []string
	for _, tag := range expandTagLists(content) {
		tag = normalizeContentTag(tag)
		if tag == "" || len(tag) > identityMaxTagChars || len(strings.Fields(tag)) > identityMaxTagWords {
			continue
		}
		if !tagContains(ct, tag) {
			ct = append(ct, tag)
		}
	}
	if len(ct) < 3 {
		return nil, nil, fmt.Errorf("\"content_tags\" needs 3 to 5 short noun phrases (1–3 words each, lowercase, no commas); got %d usable", len(ct))
	}
	var rt []string
	for _, tag := range roles {
		r, ok := NormalizeRole(tag)
		if !ok {
			continue
		}
		if !tagContains(rt, r) {
			rt = append(rt, r)
		}
	}
	if len(rt) < 1 {
		return nil, nil, fmt.Errorf("\"role_tags\" needs 1 to 3 of: %s", strings.Join(identityRoleKinds, ", "))
	}
	return ct[:min(len(ct), 5)], rt[:min(len(rt), 3)], nil
}

const (
	// identityMaxTagChars / identityMaxTagWords bound a tag to a phrase. Past
	// them the model has written a summary into a tag field, and a tag nothing
	// else will ever repeat cannot group anything.
	identityMaxTagChars = 40
	identityMaxTagWords = 3
)

// normalizeContentTag lowercases a tag, collapses its whitespace, and strips
// the punctuation that would break the storage.
//
// The COMMA matters: tags are stored comma-separated, so a tag containing one
// comes back as two tags on the next read — silently, and only for the
// documents that happened to get one. Stripped rather than rejected, because
// "escrow, closing" is a usable tag with a stray comma in it, not junk.
func normalizeContentTag(tag string) string {
	tag = strings.Map(func(r rune) rune {
		switch r {
		case ',', ';', '"', '\'':
			return ' '
		}
		return r
	}, tag)
	tag = strings.ToLower(strings.Join(strings.Fields(tag), " "))
	// The space is in the cutset so "v1 ." trims to "v1", not "v1 ": a second
	// pass must give the same tag, because writeIdentity and the search filter
	// each normalize what the other may already have normalized.
	return strings.Trim(tag, ".-· ")
}

// normalizeTagsForStorage normalizes each tag (normalizeContentTag), drops the
// ones that normalize to nothing, and drops repeats. It is what writeIdentity
// stores, so every write path stores the form the search filter compares
// against — not only the model's, which validateTags already normalized.
func normalizeTagsForStorage(tags []string) []string {
	var out []string
	for _, t := range tags {
		if t = normalizeContentTag(t); t != "" && !tagContains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// expandTagLists splits an entry that is a whole list in one string — the
// model wrote ["deed, easement, boundary survey"] for three tags — into its
// parts. Only an entry too long to be one tag is split: "Escrow, Closing" fits
// and stays one tag, as it did before.
func expandTagLists(tags []string) []string {
	var out []string
	for _, tag := range tags {
		n := normalizeContentTag(tag)
		if len(n) <= identityMaxTagChars && len(strings.Fields(n)) <= identityMaxTagWords {
			out = append(out, tag)
			continue
		}
		out = append(out, strings.FieldsFunc(tag, func(r rune) bool { return r == ',' || r == ';' })...)
	}
	return out
}

func tagContains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// DocumentIdentity returns what is recorded about a document. A document with
// no caption yet returns the zero value and no error — that is a state, not a
// failure. An unknown path IS an error.
func (s *Store) DocumentIdentity(path string) (DocIdentity, error) {
	var d DocIdentity
	var ctStr, rtStr string
	err := s.db.QueryRow(
		`SELECT gen_name, gen_summary, gen_kind, gen_source, gen_model, gen_at, gen_text_hash,
		        gen_content_tags, gen_role_tags, gen_doc_type
		   FROM documents WHERE path = ?`, path).
		Scan(&d.Name, &d.Summary, &d.Kind, &d.Source, &d.Model, &d.At, &d.TextHash, &ctStr, &rtStr, &d.DocType)
	if errors.Is(err, sql.ErrNoRows) {
		return DocIdentity{}, fmt.Errorf("raglit: no document with path %q", path)
	}
	if err != nil {
		return DocIdentity{}, err
	}
	d.ContentTags = splitTagList(ctStr)
	d.RoleTags = splitTagList(rtStr)
	return d, nil
}

// splitTagList turns a comma-separated tag column back into a slice.
func splitTagList(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// identityAsk assembles everything about THIS index that shapes an identity
// answer: the established tag vocabulary, the corpus owner's hint, and the
// registered document types the answer may choose one of.
func (s *Store) identityAsk(path, text string) (IdentityAsk, error) {
	types, err := s.DocTypeRefs()
	if err != nil {
		return IdentityAsk{}, err
	}
	corpus, err := s.captionCorpus()
	if err != nil {
		return IdentityAsk{}, err
	}
	return IdentityAsk{
		Text:       text,
		TagContext: s.TagContext(),
		IndexHint:  s.IndexHint(),
		DocTypes:   types,
		Path:       path,
		Profile:    profileFor(path, corpus),
	}, nil
}

// identityTagContextSize is how much of the index's vocabulary the prompt
// carries: enough that an established term is recognisable, short enough that
// it does not crowd out the document itself.
const identityTagContextSize = 15

// TagContext is this index's established tag vocabulary, as one line for the
// identity prompt — the mechanism that keeps "lead paint" from drifting into
// "LBP", "paint inspection" and "lead-based paint hazards" across a corpus.
// Empty for a fresh index, and empty rather than an error when the read fails:
// a caption without the vocabulary is worse than one with it, not a failure.
func (s *Store) TagContext() string {
	d, err := s.IndexDigestFor("", identityTagContextSize)
	if err != nil || len(d.Content) == 0 {
		return ""
	}
	return TagLine(d.Content)
}

// SetDocumentIdentity records what a document is and re-indexes its identity
// fragment, in one transaction — so the columns and the searchable text can
// never disagree.
//
// A person's identity (Source 'person') is what a re-run must not touch; that
// rule lives in the CALLER, because this is also how a correction is written.
func (s *Store) SetDocumentIdentity(ctx context.Context, path string, d DocIdentity) error {
	return s.setDocumentIdentity(ctx, path, d, nil)
}

// captionCorrection is the attestations-log entry a person's caption
// correction owes: a `corrected` ruling against the unit id of the caption
// it replaces, carrying the new caption as its text. Appended in the same
// transaction as the identity write, so the caption and its history can
// never disagree.
type captionCorrection struct {
	doc     string // documents.path, the attestations doc key
	unit    string // CaptionUnitID of the caption being replaced
	text    string // the new caption
	by      string // the person, as recorded
	ruledAt string // RFC3339
}

func (s *Store) setDocumentIdentity(ctx context.Context, path string, d DocIdentity, correction *captionCorrection) error {
	// The lookup is OUTSIDE the transaction on purpose. A transaction that reads
	// and then writes takes a read snapshot first, and upgrading it fails with
	// SQLITE_BUSY the instant another writer has committed — a failure
	// busy_timeout cannot wait out. Resolving the id first leaves a transaction
	// that only writes, which waits its turn like any other writer.
	//
	// Safe against a document deleted in between: the UPDATE and INSERT below
	// then affect nothing and touch no other document, because a row id is never
	// reused for a different path within a live index.
	var docID int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM documents WHERE path = ?`, path).Scan(&docID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s.noDocumentErr(ctx, "set identity", path)
		}
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if err := writeIdentity(ctx, tx, docID, d); err != nil {
		return err
	}
	if correction != nil {
		if err := appendCaptionCorrection(ctx, tx, *correction); err != nil {
			return err
		}
	}
	if _, err := setContentIDs(ctx, tx, docID); err != nil {
		return err
	}
	return tx.Commit()
}

// appendCaptionCorrection appends one `corrected` entry to the attestations
// log, after the last entry for the doc. Direct INSERT, not PutAttestations:
// that replaces the whole log (delete-then-reinsert), which would erase
// rulings this correction does not concern.
func appendCaptionCorrection(ctx context.Context, tx *sql.Tx, c captionCorrection) error {
	var next sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(seq) FROM attestations WHERE doc = ?`, c.doc).Scan(&next); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO attestations
			(doc, seq, unit, kind, blanket, text, label, note, statement, payload, ruled_by, auth, ruled_at)
		 VALUES (?,?,?,?,0,?,?,?,?,?,?,?,?)`,
		c.doc, int(next.Int64)+1, c.unit, string(attest.Corrected), c.text, "", "", "", "", c.by, "", c.ruledAt); err != nil {
		return fmt.Errorf("raglit: record caption correction: %w", err)
	}
	return nil
}

// writeIdentity is the identity half of a commit: the columns, then the one
// fragment that makes them searchable. Shared by SetDocumentIdentity and
// commitDoc so an ingest and a correction produce the identical row.
//
// Raw SQL, following the precedent TruePages set — see its comment: regenerating
// the sqlc layer with the installed toolchain corrupts the SQL text of every
// existing query, so new columns pay for themselves in raw SQL rather than in
// sixty broken ones.
func writeIdentity(ctx context.Context, tx dbExecer, docID int64, d DocIdentity) error {
	// Normalized HERE, the one point every write passes through: a person's
	// correction and an embedder's tags arrive raw, and a tag stored as
	// "Lead  Paint" would never match a filter for "lead paint".
	d.ContentTags = normalizeTagsForStorage(d.ContentTags)
	d.RoleTags = normalizeTagsForStorage(d.RoleTags)
	if _, err := tx.ExecContext(ctx,
		`UPDATE documents SET gen_name=?, gen_summary=?, gen_kind=?, gen_source=?, gen_model=?, gen_at=?, gen_text_hash=?,
		   gen_content_tags=?, gen_role_tags=?, gen_doc_type=?
		  WHERE id=?`,
		d.Name, d.Summary, d.Kind, d.Source, d.Model, d.At, d.TextHash,
		strings.Join(d.ContentTags, ","), strings.Join(d.RoleTags, ","), d.DocType, docID); err != nil {
		return fmt.Errorf("raglit: set identity: %w", err)
	}
	// One identity fragment per document, replaced rather than accumulated.
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM fragments WHERE doc_id=? AND origin=?`, docID, fragOriginIdentity); err != nil {
		return err
	}
	text := identityFragmentText(d)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	// Page 0, which is "no page": this text is not ON a page of the document,
	// and citing it as if it were would be the same lie the origin column exists
	// to prevent.
	//
	// NOT embedded, deliberately, even on an --embed index. Whether a paraphrase
	// belongs in the same vector space as the document's own words is an open
	// question to settle by measuring on a real corpus; lexically it is
	// unambiguously right, and that is the half being shipped. A summary with no
	// vector is invisible to VecSearch and ranks normally in BM25.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO fragments(doc_id, page, ord, text, start_off, end_off, page_spans, origin)
		 VALUES(?, 0, 0, ?, 0, 0, '', ?)`, docID, text, fragOriginIdentity); err != nil {
		return fmt.Errorf("raglit: index identity: %w", err)
	}
	if err := writeQuestionFragments(ctx, tx, docID, d); err != nil {
		return err
	}
	return nil
}

// writeQuestionFragments replaces the document's question fragments with
// the questions this identity run generated. It runs only for a write
// that decides the question list (a full identity ask, or a caller that
// supplied one): a tags-only write, a person's correction or a supplied
// identity carries Questions == nil and leaves the indexed questions
// alone.
//
// The replacement is built from the fragments that exist NOW. A ref is
// kept only if a current, non-generated fragment sits at its page/ord
// and carries the quoted span; a question left with no resolving ref is
// not indexed at all. That is what makes a question non-freestanding
// and regeneration self-cleaning: a fragment deleted or re-read takes
// its questions with it, and a summary that no longer matches the
// document cannot keep its questions alive.
//
// Page 0, not embedded — the same discipline as the identity fragment:
// a question is a machine's paraphrase of what the document answers,
// ranked lexically with the document's own words, never quoted as them.
func writeQuestionFragments(ctx context.Context, tx dbExecer, docID int64, d DocIdentity) error {
	if d.Questions == nil && !d.questionsSet {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM fragments WHERE doc_id=? AND origin=?`, docID, fragOriginQuestion); err != nil {
		return err
	}
	if len(d.Questions) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT page, ord, text FROM fragments
		  WHERE doc_id=? AND origin NOT IN (?,?,?)
		  ORDER BY page, ord`, docID, fragOriginIdentity, fragOriginFields, fragOriginQuestion)
	if err != nil {
		return err
	}
	own := map[[2]int]string{}
	for rows.Next() {
		var page, ord int
		var text string
		if err := rows.Scan(&page, &ord, &text); err != nil {
			rows.Close()
			return err
		}
		if _, ok := own[[2]int{page, ord}]; !ok {
			own[[2]int{page, ord}] = text
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, q := range d.Questions {
		var refs []QuestionRef
		for _, r := range q.Refs {
			text, ok := own[[2]int{r.Page, r.Ord}]
			if !ok || !quoteInFragment(r.Quote, text) {
				continue
			}
			refs = append(refs, r)
		}
		if len(refs) == 0 {
			continue
		}
		refsJSON, err := marshalQuestionRefs(refs)
		if err != nil {
			return fmt.Errorf("raglit: index question: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO fragments(doc_id, page, ord, text, start_off, end_off, page_spans, origin, refs)
			 VALUES(?, 0, 0, ?, 0, 0, '', ?, ?)`, docID, questionFragmentText(q, d.Model), fragOriginQuestion, refsJSON); err != nil {
			return fmt.Errorf("raglit: index question: %w", err)
		}
	}
	return nil
}

// quoteInFragment reports whether the quoted span appears in the
// fragment's text, whitespace- and case-insensitively — a quote is a
// justification for a human to verify, not a byte-exact hash, and a
// fragment re-wrapped on re-ingest must not orphan its questions.
func quoteInFragment(quote, text string) bool {
	return strings.Contains(strings.ToLower(strings.Join(strings.Fields(text), " ")),
		strings.ToLower(strings.Join(strings.Fields(quote), " ")))
}

// questionFragmentText is what gets INDEXED for one question: the
// question itself, under a line saying what it is. The refs are not in
// the text — they belong on the fragment row, and searchable text must
// not carry a quoted span twice.
func questionFragmentText(q AnsweredQuestion, model string) string {
	who := "generated by " + model
	if strings.TrimSpace(model) == "" {
		who = "generated"
	}
	return fmt.Sprintf("[generated question — %s; NOT the document's own words]\n%s", who, q.Question)
}

// dbExecer is the sliver of *sql.Tx / *sql.DB that writeIdentity needs.
type dbExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// IdentityText is the text a caption is written from: the reading IN FORCE for
// each page, not the machine's first attempt at it.
//
// The distinction is the whole of why this function exists. Fragments hold what
// OCR produced, and they are deliberately NOT rewritten when a person corrects a
// page — re-fragmenting would move every offset and invalidate every citation
// already taken. So a correction lives in `page_readings` as the active reading,
// and anything that wants what the document SAYS has to go there.
//
// Captioning is exactly such a consumer, and the case that proves it is the one
// this was found on: a disputed record of survey whose corrected page fixed the
// surveyor's name and certificate number. Those are the facts a caption states.
// Written from fragments, the caption would have asserted, in a machine's voice
// and at the top of a document list, the very reading a person had already ruled
// wrong.
//
// Pages with no ruling fall back to the indexed text, so a corpus nobody has
// corrected — the overwhelming majority — is unaffected and pays one indexed
// lookup.
func (s *Store) IdentityText(ctx context.Context, path string) (string, error) {
	active, err := s.ActiveReadings(ctx, path)
	if err != nil {
		return "", err
	}
	if len(active) == 0 {
		c, err := s.DocText(path, 0, 0, 0)
		if err != nil {
			return "", err
		}
		return c.Text, nil
	}
	// Page grain, honouring page_spans — a reading is per page, so the text it
	// replaces has to be identified per page too. DocText's grouping attributes a
	// stitched fragment wholly to the page it opened on, which would overlay the
	// correction onto the wrong page's worth of text.
	pages, err := s.TruePages(path)
	if err != nil {
		return "", err
	}
	if len(pages) == 0 {
		c, err := s.DocText(path, 0, 0, 0)
		if err != nil {
			return "", err
		}
		return c.Text, nil
	}
	parts := make([]string, 0, len(pages))
	for _, p := range pages {
		if r, ok := active[p.Page]; ok && strings.TrimSpace(r.Text) != "" {
			parts = append(parts, r.Text)
			continue
		}
		parts = append(parts, p.Text)
	}
	return strings.Join(parts, pageSep), nil
}

// documentTextHash fingerprints a document's indexed words — the same measure
// commitDoc applies to what it just committed.
func (s *Store) documentTextHash(ctx context.Context, path string) (string, error) {
	_ = ctx
	c, err := s.DocText(path, 0, 0, 0)
	if err != nil {
		return "", err
	}
	return IdentityTextHash(c.Text), nil
}

// Errors IdentifyDocument returns for the two states that are not failures.
var (
	// ErrNoIdentifier means this store was never given a model to caption with.
	ErrNoIdentifier = errors.New("raglit: no identity model configured")
	// ErrIdentityKept means the document already has an identity that this run
	// must not replace — a person's, or a machine's without --force.
	ErrIdentityKept = errors.New("raglit: identity already recorded")
)

// IdentifyDocument captions one already-indexed document: read its indexed text,
// ask the model what it is, store it. This is the re-runnable half — a corpus of
// 406 documents is not going to be re-OCR'd to get captions, and a caption is
// worth having on documents indexed long before this existed.
//
// force replaces a MACHINE caption. It does not replace a PERSON's: someone who
// corrected a caption did so because the model's was wrong, and re-running the
// same model on the same text produces the same wrong answer. Changing a
// person's caption is done by recording another one.
func (s *Store) IdentifyDocument(ctx context.Context, path string, force bool) (DocIdentity, error) {
	cur, err := s.DocumentIdentity(path)
	if err != nil {
		return DocIdentity{}, err
	}
	if cur.ByPerson() || (!cur.Empty() && !force) {
		return cur, ErrIdentityKept
	}
	idf := s.identity()
	if idf == nil {
		return DocIdentity{}, ErrNoIdentifier
	}
	// The document's own words — origin='' excludes the last caption of it — and
	// the reading in force where a person has corrected one. See IdentityText.
	text, err := s.IdentityText(ctx, path)
	if err != nil {
		return DocIdentity{}, err
	}
	ask, err := s.identityAsk(path, text)
	if err != nil {
		return DocIdentity{}, err
	}
	id, err := idf.Identify(ctx, ask)
	if err != nil {
		return DocIdentity{}, err
	}
	// Hashed on the INDEXED text, not on the text the model read. The two differ
	// when a person has corrected a page — IdentityText overlays the reading in
	// force — and commitDoc can only compare what it commits, which is
	// fragments. Measuring both sides the same way keeps a corrected document
	// from reading as permanently stale. A correction has its own edge; see
	// AddPageReading.
	id.TextHash, _ = s.documentTextHash(ctx, path)
	if err := s.SetDocumentIdentity(ctx, path, id); err != nil {
		return DocIdentity{}, err
	}
	return id, nil
}

// RecordIdentity is a PERSON saying what a document is. It supersedes whatever
// the machine said and is not regenerated afterwards.
//
// Fields left empty keep what is already recorded, so correcting only the name
// does not silently blank the summary. by is recorded in Model's place — the
// column names who produced the claim, and for a person that is the person.
func (s *Store) RecordIdentity(ctx context.Context, path string, d DocIdentity, by string) (DocIdentity, error) {
	cur, err := s.DocumentIdentity(path)
	if err != nil {
		return DocIdentity{}, err
	}
	out := DocIdentity{
		// A person's caption carries the CURRENT text's hash, so a later re-read
		// does not mark it stale — it would not be regenerated anyway, and a
		// permanent "stale" on a ruling nobody will overturn is noise.
		TextHash: cur.TextHash,
		Name:     firstNonBlank(d.Name, cur.Name),
		Summary:  firstNonBlank(d.Summary, cur.Summary),
		Kind:     firstNonBlank(d.Kind, cur.Kind),
		// Tags are the machine's until a person supplies their own; a correction
		// to the name does not silently blank the tags.
		// Normalized here as well as in writeIdentity, so what this returns is
		// what was stored.
		ContentTags: normalizeTagsForStorage(firstNonEmpty(d.ContentTags, cur.ContentTags)),
		RoleTags:    normalizeTagsForStorage(firstNonEmpty(d.RoleTags, cur.RoleTags)),
		DocType:     firstNonBlank(d.DocType, cur.DocType),
		Source:      IdentityByPerson,
		Model:       strings.TrimSpace(by),
		At:          time.Now().UnixNano(),
	}
	if strings.TrimSpace(out.Name) == "" {
		return DocIdentity{}, fmt.Errorf("raglit: an identity needs a name")
	}
	if out.Kind != "" {
		kind, ok := NormalizeKind(out.Kind)
		if !ok {
			return DocIdentity{}, fmt.Errorf("raglit: kind %q is not one of: %s",
				out.Kind, strings.Join(allKindNames(), ", "))
		}
		out.Kind = kind
	}
	// A correction, not an overwrite: when a previous caption exists and
	// its name differs, the log keeps a `corrected` entry keyed on the
	// OLD caption's unit id, so a packet that cited the old caption
	// resolves against the version it cited and the old verdicts orphan
	// instead of attaching to the new words. A first caption has nothing
	// to correct and a same-name re-record changes nothing to record.
	var correction *captionCorrection
	if cur.Name != "" && cur.Name != out.Name {
		correction = &captionCorrection{
			doc:     path,
			unit:    CaptionUnitID(cur.Name, cur.TextHash),
			text:    out.Name,
			by:      strings.TrimSpace(by),
			ruledAt: time.Now().UTC().Format(time.RFC3339),
		}
	}
	if err := s.setDocumentIdentity(ctx, path, out, correction); err != nil {
		return DocIdentity{}, err
	}
	return out, nil
}

// firstNonEmpty returns the first non-empty slice, or nil.
func firstNonEmpty(ss ...[]string) []string {
	for _, s := range ss {
		if len(s) > 0 {
			return s
		}
	}
	return nil
}

func firstNonBlank(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// IdentityStatus is one document's identity, for a listing.
type IdentityStatus struct {
	Path string `json:"path"`
	DocIdentity
}

// DocumentsMissingTags lists documents that HAVE a caption but no tags — a
// corpus captioned before tags existed. Its own selector rather than a flag on
// the one above, because the two are different work: one needs a caption
// written, the other needs a caption LEFT ALONE and two columns filled in.
func (s *Store) DocumentsMissingTags() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT path FROM documents
		  WHERE TRIM(gen_name) <> '' AND TRIM(gen_content_tags) = ''
		  ORDER BY added_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// TagDocument fills in a document's tags WITHOUT touching its caption.
//
// The caption's authorship is preserved exactly — a person's stays a person's,
// a machine's keeps the model and timestamp that wrote it — because tags are
// not a re-reading of the document, they are two columns that were never asked
// for. Returns ErrIdentityKept when the document already has tags, unless
// forced.
func (s *Store) TagDocument(ctx context.Context, path string, force bool) (DocIdentity, error) {
	cur, err := s.DocumentIdentity(path)
	if err != nil {
		return DocIdentity{}, err
	}
	if cur.Empty() {
		return DocIdentity{}, fmt.Errorf("raglit: %s has no caption to tag — run identify first", path)
	}
	if len(cur.ContentTags) > 0 && !force {
		return cur, ErrIdentityKept
	}
	idf := s.identity()
	if idf == nil {
		return DocIdentity{}, ErrNoIdentifier
	}
	text, err := s.IdentityText(ctx, path)
	if err != nil {
		return DocIdentity{}, err
	}
	ask, err := s.identityAsk(path, text)
	if err != nil {
		return DocIdentity{}, err
	}
	content, roles, err := idf.IdentifyTags(ctx, ask)
	if err != nil {
		return DocIdentity{}, err
	}
	out := cur
	out.ContentTags, out.RoleTags = content, roles
	if err := s.SetDocumentIdentity(ctx, path, out); err != nil {
		return DocIdentity{}, err
	}
	return out, nil
}

// DocumentsMissingIdentity lists the paths of indexed documents with no caption
// yet, oldest first — the work list for `raglit identify`. A corpus indexed
// before identity existed is entirely this list.
func (s *Store) DocumentsMissingIdentity() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT path FROM documents WHERE TRIM(gen_name) = '' ORDER BY added_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Identities lists every document's identity, newest first, including the ones
// with none — a corpus's captioning coverage is exactly as interesting as the
// captions.
func (s *Store) Identities() ([]IdentityStatus, error) {
	rows, err := s.db.Query(
		`SELECT path, gen_name, gen_summary, gen_kind, gen_source, gen_model, gen_at,
		        gen_content_tags, gen_role_tags, gen_doc_type
		   FROM documents ORDER BY added_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IdentityStatus
	for rows.Next() {
		var st IdentityStatus
		var ctStr, rtStr string
		if err := rows.Scan(&st.Path, &st.Name, &st.Summary, &st.Kind, &st.Source, &st.Model, &st.At, &ctStr, &rtStr, &st.DocType); err != nil {
			return nil, err
		}
		st.ContentTags = splitTagList(ctStr)
		st.RoleTags = splitTagList(rtStr)
		out = append(out, st)
	}
	return out, rows.Err()
}

// identityFragmentText is what gets INDEXED for an identity — the caption, the
// kind and the summary as one searchable unit.
//
// It leads with a line saying what it is. The origin column is how code tells a
// paraphrase from the document, but text travels: a fragment reaches a search
// result, a context window, a person's clipboard. Whatever carries it, it should
// arrive saying that a machine wrote it.
func identityFragmentText(d DocIdentity) string {
	if d.Empty() {
		return ""
	}
	who := "generated by " + d.Model
	switch {
	case d.ByPerson():
		who = "recorded by a person"
	case d.Source == IdentitySupplied:
		who = "supplied with the document by " + d.Model
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[what this document is — a description, %s; NOT the document's own words]\n", who)
	if d.Name != "" {
		b.WriteString("NAME: " + d.Name + "\n")
	}
	if d.Kind != "" {
		b.WriteString("KIND: " + d.Kind + "\n")
	}
	if len(d.ContentTags) > 0 {
		b.WriteString("CONTENT: " + strings.Join(d.ContentTags, ", ") + "\n")
	}
	if len(d.RoleTags) > 0 {
		b.WriteString("ROLE: " + strings.Join(d.RoleTags, ", ") + "\n")
	}
	if d.DocType != "" {
		b.WriteString("TYPE: " + d.DocType + "\n")
	}
	if d.Summary != "" {
		b.WriteString("\n" + d.Summary + "\n")
	}
	return b.String()
}

// SupplyIdentity records the caption a document will carry when its next
// ingest commits: name required, summary cut to identityMaxSummaryChars (no
// minimum: a supplied summary is what the caller had), recorded as
// IdentitySupplied by `by`. It is consumed by that commit.
func (s *Store) SupplyIdentity(path string, d DocIdentity, by string) error {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" {
		return fmt.Errorf("raglit: a supplied identity needs a name")
	}
	if r := []rune(strings.TrimSpace(d.Summary)); len(r) > identityMaxSummaryChars {
		d.Summary = string(r[:identityMaxSummaryChars])
	} else {
		d.Summary = string(r)
	}
	d.Source, d.Model, d.At = IdentitySupplied, by, time.Now().Unix()
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO supplied_identities(path, identity) VALUES(?, ?)
		ON CONFLICT(path) DO UPDATE SET identity = excluded.identity`, path, string(b))
	return err
}

// takeSuppliedIdentity returns and removes the identity supplied for path.
func takeSuppliedIdentity(ctx context.Context, tx *sql.Tx, path string) (DocIdentity, bool, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT identity FROM supplied_identities WHERE path = ?`, path).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DocIdentity{}, false, nil
	}
	if err != nil {
		return DocIdentity{}, false, err
	}
	var d DocIdentity
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return DocIdentity{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM supplied_identities WHERE path = ?`, path); err != nil {
		return DocIdentity{}, false, err
	}
	return d, true, nil
}
