package raglit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/iodesystems/agentkit/llm"
)

// Filling out a document type's schema — see doctype.go for why types exist.
//
// One row per document, replaced rather than accumulated, and written into the
// index as ONE fragment marked origin='fields'. The fragment is what makes an
// extraction worth having: a query for a work-order number, a part code or a
// patient identifier ranks the document that carries it, and none of those
// strings appear anywhere the ordinary transcript indexes them usefully — they
// sit in a box on a form, surrounded by boilerplate that every other document
// of the type also has.
//
// Marked, like the identity summary, for the same reason: a filled-in form is a
// model's reading of a document, and an agent quoting a field as the document's
// own words is quoting a paraphrase of a box on a page.

// DocFields is what a document's type schema says, filled out.
type DocFields struct {
	Type   string          `json:"type"`
	Fields json.RawMessage `json:"fields"`
	// Source is 'machine' or 'person'. A person's extraction is never
	// regenerated over — the same rule a person's caption follows.
	Source   string `json:"source,omitempty"`
	Model    string `json:"model,omitempty"`
	At       int64  `json:"at,omitempty"`
	TextHash string `json:"text_hash,omitempty"`
	// TypeHash fingerprints the type DEFINITION these fields were read under
	// (DocType.Hash), so an extraction that answers a schema's older questions
	// can be told from one that answers its current ones. Empty means unknown,
	// which is treated as stale.
	TypeHash string `json:"type_hash,omitempty"`
}

// Empty reports whether nothing has been extracted for this document.
func (f DocFields) Empty() bool {
	return strings.TrimSpace(f.Type) == "" || len(f.Fields) == 0
}

// ByPerson reports whether a person wrote these fields.
func (f DocFields) ByPerson() bool { return f.Source == IdentityByPerson }

// fragOriginFields marks the one fragment per document that holds the filled-out
// schema. See the schema note on fragments.origin.
const fragOriginFields = "fields"

// DocumentFields returns what has been extracted for a document. A document
// with no extraction returns the zero value and no error — that is a state, not
// a failure. An unknown path IS an error.
func (s *Store) DocumentFields(path string) (DocFields, error) {
	var f DocFields
	var fields string
	err := s.db.QueryRow(
		`SELECT f.type, f.fields, f.source, f.model, f.at, f.text_hash, f.type_hash
		   FROM doc_fields f JOIN documents d ON d.id = f.doc_id
		  WHERE d.path = ?`, path).
		Scan(&f.Type, &fields, &f.Source, &f.Model, &f.At, &f.TextHash, &f.TypeHash)
	if errors.Is(err, sql.ErrNoRows) {
		// Distinguish "no extraction" from "no such document".
		var n int
		if e := s.db.QueryRow(`SELECT COUNT(*) FROM documents WHERE path = ?`, path).Scan(&n); e != nil {
			return DocFields{}, e
		}
		if n == 0 {
			return DocFields{}, fmt.Errorf("raglit: no document with path %q", path)
		}
		return DocFields{}, nil
	}
	if err != nil {
		return DocFields{}, err
	}
	f.Fields = json.RawMessage(fields)
	return f, nil
}

// SetDocumentFields records an extraction and re-indexes its fragment, in one
// transaction — so the row and the searchable text can never disagree.
//
// A person's extraction is what a re-run must not touch; that rule lives in the
// CALLER, because this is also how a correction is written.
//
// On a branch, a document only the parent holds is an error wrapping
// ErrParentOnly.
func (s *Store) SetDocumentFields(ctx context.Context, path string, f DocFields) error {
	var docID int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM documents WHERE path = ?`, path).Scan(&docID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s.noDocumentErr(ctx, "set fields", path)
		}
		return err
	}
	if len(f.Fields) == 0 {
		f.Fields = json.RawMessage("{}")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO doc_fields(doc_id, type, fields, source, model, at, text_hash, type_hash)
		 VALUES(?,?,?,?,?,?,?,?)
		 ON CONFLICT(doc_id) DO UPDATE SET
		   type=excluded.type, fields=excluded.fields, source=excluded.source,
		   model=excluded.model, at=excluded.at, text_hash=excluded.text_hash,
		   type_hash=excluded.type_hash`,
		docID, f.Type, string(f.Fields), f.Source, f.Model, f.At, f.TextHash, f.TypeHash); err != nil {
		return fmt.Errorf("raglit: set fields: %w", err)
	}
	// The document's recorded type follows the extraction, so a document that
	// resolved as one type and was then extracted as another does not read as
	// both.
	if _, err := tx.ExecContext(ctx,
		`UPDATE documents SET gen_doc_type=? WHERE id=?`, f.Type, docID); err != nil {
		return err
	}
	if err := replaceFieldsFragment(ctx, tx, docID, f); err != nil {
		return err
	}
	if _, err := setContentIDs(ctx, tx, docID); err != nil {
		return err
	}
	return tx.Commit()
}

// replaceFieldsFragment writes the one searchable fragment per document,
// replaced rather than accumulated.
func replaceFieldsFragment(ctx context.Context, tx dbExecer, docID int64, f DocFields) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM fragments WHERE doc_id=? AND origin=?`, docID, fragOriginFields); err != nil {
		return err
	}
	text := fieldsFragmentText(f)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO fragments(doc_id, page, ord, text, origin) VALUES(?,0,0,?,?)`,
		docID, text, fragOriginFields)
	return err
}

// fieldsFragmentText flattens an extraction into the text BM25 ranks.
//
// "label: value" lines rather than the JSON: a lexical index over `{"po_number":
// "4471"}` ranks the punctuation and the word "number" alongside the value
// somebody is actually searching for. Nested objects and arrays are flattened
// with their path, so a line item's part code is findable without the reader
// having to know the schema.
func fieldsFragmentText(f DocFields) string {
	var b strings.Builder
	b.WriteString("TYPE: " + f.Type + "\n\n")
	var v any
	if json.Unmarshal(f.Fields, &v) != nil {
		return b.String()
	}
	lines := flattenFields("", v)
	sort.Strings(lines)
	b.WriteString(strings.Join(lines, "\n"))
	return b.String()
}

// flattenFields renders a decoded JSON value as "path: value" lines, skipping
// nulls — an absent field is not a fact and must not be indexed as one.
func flattenFields(prefix string, v any) []string {
	switch t := v.(type) {
	case map[string]any:
		var out []string
		for k, sub := range t {
			out = append(out, flattenFields(joinFieldPath(prefix, k), sub)...)
		}
		return out
	case []any:
		var out []string
		for i, sub := range t {
			out = append(out, flattenFields(joinFieldPath(prefix, strconv.Itoa(i+1)), sub)...)
		}
		return out
	case nil:
		return nil
	case bool:
		return []string{prefix + ": " + strconv.FormatBool(t)}
	case float64:
		return []string{prefix + ": " + strconv.FormatFloat(t, 'f', -1, 64)}
	case string:
		if strings.TrimSpace(t) == "" {
			return nil
		}
		return []string{prefix + ": " + t}
	default:
		return []string{fmt.Sprintf("%s: %v", prefix, t)}
	}
}

func joinFieldPath(prefix, key string) string {
	key = strings.ReplaceAll(key, "_", " ")
	if prefix == "" {
		return key
	}
	return prefix + " " + key
}

// The extraction call.

// extractToolName is the tool the schema is presented as.
const extractToolName = "emit_fields"

// extractPrompt is the standing part of the extraction instruction. The type's
// own prompt goes after it, because that is the part that knows the documents.
const extractPrompt = `Read the document below and fill out the fields described by the schema.
Output ONLY a JSON object matching the schema.

- Take every value from what the document SAYS. Do not compute a field the
  document does not state, do not carry one over from what a document of this
  type usually says, and do not infer one from the document's title.
- A field the document is silent about is null. A form with a box left blank is
  a document that did not state it, and a plausible value there is worse than
  nothing — it is a guess that will be read as a record.
- Copy identifiers, reference numbers and dates EXACTLY as printed, including
  leading zeros, letter prefixes and punctuation. Do not normalise them.
- Where the document is genuinely ambiguous or unreadable at a field, leave it
  null rather than choosing.`

// ExtractFields fills out a document's type schema and stores the result.
//
// Returns ErrIdentityKept when an extraction already exists (unless forced), and
// when a person wrote it — a person's extraction is never regenerated, forced or
// not.
func (s *Store) ExtractFields(ctx context.Context, path string, force bool) (DocFields, error) {
	cur, err := s.DocumentFields(path)
	if err != nil {
		return DocFields{}, err
	}
	if cur.ByPerson() {
		return cur, ErrIdentityKept
	}
	id, err := s.DocumentIdentity(path)
	if err != nil {
		return DocFields{}, err
	}
	if strings.TrimSpace(id.DocType) == "" {
		return DocFields{}, ErrNoDocType
	}
	t, err := s.DocTypeByName(id.DocType)
	if err != nil {
		return DocFields{}, err
	}
	// An extraction that answers the type's CURRENT questions is done. One that
	// answers an older schema's is not — see FieldsStaleness.
	if !cur.Empty() && !force {
		why, serr := s.fieldsStaleness(ctx, path, cur, t)
		if serr != nil {
			return DocFields{}, serr
		}
		if why == FieldsCurrent {
			return cur, ErrIdentityKept
		}
	}
	idf := s.identity()
	if idf == nil {
		return DocFields{}, ErrNoIdentifier
	}
	text, err := s.IdentityText(ctx, path)
	if err != nil {
		return DocFields{}, err
	}
	got, err := idf.ExtractFields(ctx, text, t, s.IndexHint())
	if err != nil {
		return DocFields{}, err
	}
	got.TextHash, _ = s.documentTextHash(ctx, path)
	got.TypeHash = t.Hash()
	if err := s.SetDocumentFields(ctx, path, got); err != nil {
		return DocFields{}, err
	}
	return got, nil
}

// ErrNoDocType is a document that has not resolved as any registered type.
// Not a failure: most documents in most corpora are not forms.
var ErrNoDocType = errors.New("raglit: this document is not one of the index's document types")

// ExtractFields asks the model to fill out one type's schema.
//
// The type's schema becomes the tool's parameters, so the SAME fix loop that
// holds identity to its shape holds an extraction to the corpus owner's — a
// schema authored months ago is enforced by the machinery that was already
// here, rather than by a second, worse copy of it.
func (id *Identifier) ExtractFields(ctx context.Context, text string, t DocType, hint string) (DocFields, error) {
	if n := contentChars(text); n < identityMinTextChars {
		return DocFields{}, &ErrIdentityTooShort{Chars: n}
	}
	if err := ValidateFieldSchema(t.Schema); err != nil {
		return DocFields{}, err
	}
	var params map[string]any
	if err := json.Unmarshal(t.Schema, &params); err != nil {
		return DocFields{}, fmt.Errorf("raglit: field schema: %w", err)
	}
	var td llm.ToolDef
	td.Type = "function"
	td.Function.Name = extractToolName
	td.Function.Description = "Emit the fields of this " + t.Name + "."
	td.Function.Parameters = params

	var b strings.Builder
	b.WriteString(extractPrompt)
	b.WriteString(HintBlock(hint))
	b.WriteString("\n\nTHIS DOCUMENT IS A " + strings.ToUpper(t.Name) + ".")
	if t.Description != "" {
		b.WriteString(" " + t.Description)
	}
	if strings.TrimSpace(t.Prompt) != "" {
		b.WriteString("\n\nHOW TO READ ONE:\n" + strings.TrimSpace(t.Prompt))
	}
	b.WriteString("\n\nSCHEMA:\n" + string(t.Schema))
	b.WriteString("\n\nDOCUMENT:\n" + identityExcerpt(text))

	sub := &Identifier{
		Client: id.Client, Model: id.Model, MaxRetries: id.MaxRetries,
		validator: newValidator(td),
		maxTokens: fieldsMaxTokens,
	}
	var out DocFields
	err := sub.ask(ctx, b.String(), extractToolName, schemaShapeHint(t.Schema), func(js string) error {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal([]byte(js), &probe); err != nil {
			return fmt.Errorf("unparseable: %v", err)
		}
		// A model handed a schema will sometimes answer with the schema. An
		// extraction that is a copy of its own instructions is not a record, and
		// it validates cleanly, so it has to be caught here.
		if _, echoed := probe["properties"]; echoed {
			return fmt.Errorf("that is the schema, not its values — emit the fields as read from the document")
		}
		// The validator above never descends into arrays, so a member that
		// breaks its items schema would be stored unchecked. Reject it here,
		// with the field and index named, and the fix loop re-prompts.
		if err := validateArrayItems(t.Schema, []byte(js)); err != nil {
			return err
		}
		out = DocFields{Type: t.Name, Fields: json.RawMessage(js)}
		return nil
	})
	if err != nil {
		return DocFields{}, fmt.Errorf("extract %s: %w", t.Name, err)
	}
	out.Source = IdentityByMachine
	out.Model = id.Model
	out.At = time.Now().UnixNano()
	out.TypeHash = t.Hash()
	return out, nil
}

// validateArrayItems checks every member of every top-level array property
// against that property's `items` schema. The agentkit validator that runs
// first checks a top-level array only to be an array; it never descends into
// its members, so an array of objects whose members are strings, or objects
// missing a required key, passes. This is the one level deeper, and only
// that: the top level itself, and non-array values, stay the validator's job.
//
// Top-level properties are walked in sorted order and only the first failure
// is returned, phrased as an instruction naming the field path and member
// index (e.g. "observations[1].text: expected string, got number"), so a
// fix loop corrects one bad member without re-emitting a correct list.
// Recursion is schema-guided and bounded by the schema's depth, never the
// data's: an absent field, an empty array, an `items` with no usable type,
// or an array property with no `items` is not a violation.
func validateArrayItems(schema, extracted json.RawMessage) error {
	var top struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(schema, &top) != nil || len(top.Properties) == 0 {
		return nil
	}
	var values map[string]any
	if json.Unmarshal(extracted, &values) != nil {
		return nil
	}
	names := make([]string, 0, len(top.Properties))
	for name := range top.Properties {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var prop schemaShape
		if json.Unmarshal(top.Properties[name], &prop) != nil || prop.Type != "array" || len(prop.Items) == 0 {
			continue
		}
		members, ok := values[name].([]any)
		if !ok {
			continue
		}
		for i, member := range members {
			if err := checkAgainstSchema(prop.Items, member, fmt.Sprintf("%s[%d]", name, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// schemaShape is the subset of a JSON Schema this check reads. Type is a
// plain string, so a schema whose type is a union (["string", "null"]) fails
// to unmarshal and is treated as having no usable type, like a missing one.
type schemaShape struct {
	Type       string                     `json:"type"`
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
	Items      json.RawMessage            `json:"items"`
}

// checkAgainstSchema checks one decoded JSON value against one schema node:
// its JSON kind first, then — for objects — required keys present and
// present keys of the right kind, recursing into nested arrays and nested
// objects. A node with no usable type skips its whole subtree.
func checkAgainstSchema(schema json.RawMessage, value any, path string) error {
	var s schemaShape
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	switch s.Type {
	case "string", "number", "integer", "boolean", "object", "array", "null":
	default:
		return nil
	}
	if !kindMatches(s.Type, value) {
		return fmt.Errorf("%s: expected %s, got %s", path, s.Type, jsonKind(value))
	}
	switch s.Type {
	case "object":
		obj := value.(map[string]any)
		for _, key := range s.Required {
			if _, present := obj[key]; !present {
				return fmt.Errorf("%s.%s: missing required key", path, key)
			}
		}
		names := make([]string, 0, len(s.Properties))
		for name := range s.Properties {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if sub, present := obj[name]; present {
				if err := checkAgainstSchema(s.Properties[name], sub, path+"."+name); err != nil {
					return err
				}
			}
		}
	case "array":
		if len(s.Items) == 0 {
			return nil
		}
		for i, member := range value.([]any) {
			if err := checkAgainstSchema(s.Items, member, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case "integer":
		// kindMatches accepted any number; an integer is a whole one.
		if f := value.(float64); f != float64(int64(f)) {
			return fmt.Errorf("%s: expected integer, got number", path)
		}
	}
	return nil
}

func kindMatches(declared string, value any) bool {
	switch declared {
	case "string":
		_, ok := value.(string)
		return ok
	case "number", "integer":
		_, ok := value.(float64)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "null":
		return value == nil
	}
	return false
}

func jsonKind(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", value)
	}
}

// schemaShapeHint is the shape quoted back at the model on a retry: its own
// field names with elided values, which is shorter than the schema and says the
// same thing about what was wanted.
func schemaShapeHint(raw json.RawMessage) string {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if json.Unmarshal(raw, &s) != nil || len(s.Properties) == 0 {
		return "{...}"
	}
	names := make([]string, 0, len(s.Properties))
	for k := range s.Properties {
		names = append(names, `"`+k+`":...`)
	}
	sort.Strings(names)
	return "{" + strings.Join(names, ",") + "}"
}

// RecordFields is a PERSON's extraction: what they say the fields are. Never
// regenerated over.
func (s *Store) RecordFields(ctx context.Context, path string, f DocFields, by string) (DocFields, error) {
	cur, err := s.DocumentFields(path)
	if err != nil {
		return DocFields{}, err
	}
	// The type falls back to what the DOCUMENT resolved as, not only to a prior
	// extraction: a person recording fields for the first time should not have
	// to restate a type the identity already established.
	resolved := ""
	if id, ierr := s.DocumentIdentity(path); ierr == nil {
		resolved = id.DocType
	}
	out := DocFields{
		Type:     firstNonBlank(f.Type, cur.Type, resolved),
		Fields:   f.Fields,
		Source:   IdentityByPerson,
		Model:    strings.TrimSpace(by),
		At:       time.Now().UnixNano(),
		TextHash: cur.TextHash,
		TypeHash: cur.TypeHash,
	}
	if strings.TrimSpace(out.Type) == "" {
		return DocFields{}, fmt.Errorf("raglit: an extraction needs a document type")
	}
	if len(out.Fields) == 0 {
		return DocFields{}, fmt.Errorf("raglit: an extraction needs fields")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(out.Fields, &probe); err != nil {
		return DocFields{}, fmt.Errorf("raglit: fields must be a JSON object: %w", err)
	}
	if err := s.SetDocumentFields(ctx, path, out); err != nil {
		return DocFields{}, err
	}
	return out, nil
}

// DocumentsMissingFields lists documents that resolved as a registered type but
// have no extraction yet — the work list for `raglit fields`.
func (s *Store) DocumentsMissingFields() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT d.path FROM documents d
		   LEFT JOIN doc_fields f ON f.doc_id = d.id
		  WHERE TRIM(d.gen_doc_type) <> '' AND f.doc_id IS NULL
		  ORDER BY d.added_at`)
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

// FieldsCoverage counts, per registered type, how many documents resolved as it
// and how many have been extracted. What `raglit fields --list` reports.
type FieldsCoverage struct {
	Type      string `json:"type"`
	Resolved  int    `json:"resolved"`
	Extracted int    `json:"extracted"`
	// Stale is extractions that answer an older schema or an older transcript.
	// Counted separately from Extracted because "88 of 88 extracted" over a
	// schema edited yesterday is a coverage report that lies.
	Stale int `json:"stale,omitempty"`
}

// FieldsCoverage reports extraction coverage per type, most-resolved first.
func (s *Store) FieldsCoverage() ([]FieldsCoverage, error) {
	rows, err := s.db.Query(
		`SELECT d.gen_doc_type, COUNT(*), COUNT(f.doc_id)
		   FROM documents d LEFT JOIN doc_fields f ON f.doc_id = d.id
		  WHERE TRIM(d.gen_doc_type) <> ''
		  GROUP BY d.gen_doc_type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FieldsCoverage
	for rows.Next() {
		var c FieldsCoverage
		if err := rows.Scan(&c.Type, &c.Resolved, &c.Extracted); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	stale, err := s.FieldsStaleness()
	if err != nil {
		return nil, err
	}
	byType := make(map[string]int, len(stale))
	for _, st := range stale {
		byType[NormalizeTypeName(st.Type)]++
	}
	for i := range out {
		out[i].Stale = byType[NormalizeTypeName(out[i].Type)]
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Resolved != out[j].Resolved {
			return out[i].Resolved > out[j].Resolved
		}
		return out[i].Type < out[j].Type
	})
	return out, nil
}

// Staleness — an extraction that answers questions nobody is asking any more.
//
// A schema is edited: a field is added, a description sharpened, the reading
// instructions corrected because the first hundred extractions got a column
// wrong. Every extraction already made answers the OLD questions, and there is
// no way to tell that from the record — it carries the right type name and a
// plausible set of values, and the field somebody just added is simply absent,
// which is indistinguishable from a document that did not state it.
//
// So an extraction records what it was read FROM (text_hash) and what it was
// read UNDER (type_hash), and a mismatch on either is work owed. This is the
// same rule identity follows for gen_text_hash, one seam over.

// FieldsStale says why an extraction is not current, or that it is.
type FieldsStale string

const (
	FieldsCurrent     FieldsStale = ""             // answers the type's current questions, from the document's current text
	FieldsNone        FieldsStale = "none"         // never extracted
	FieldsSchemaMoved FieldsStale = "schema"       // the type definition changed under it
	FieldsTextMoved   FieldsStale = "text"         // the document's transcript changed under it
	FieldsTypeGone    FieldsStale = "type removed" // the type it was read under is no longer registered
	FieldsTypeChanged FieldsStale = "type differs" // the document now resolves as a DIFFERENT type
)

// Stale reports whether this is anything other than current.
func (f FieldsStale) Stale() bool { return f != FieldsCurrent }

// Reason is a phrase for a report.
func (f FieldsStale) Reason() string {
	switch f {
	case FieldsCurrent:
		return "current"
	case FieldsNone:
		return "never extracted"
	case FieldsSchemaMoved:
		return "the schema changed under it"
	case FieldsTextMoved:
		return "the document was re-read under it"
	case FieldsTypeGone:
		return "its type is no longer registered"
	case FieldsTypeChanged:
		return "the document now resolves as a different type"
	}
	return string(f)
}

// fieldsStaleness compares one extraction against the type as it stands now and
// the document's text as it stands now.
func (s *Store) fieldsStaleness(ctx context.Context, path string, f DocFields, t DocType) (FieldsStale, error) {
	if f.Empty() {
		return FieldsNone, nil
	}
	if NormalizeTypeName(f.Type) != NormalizeTypeName(t.Name) {
		return FieldsTypeChanged, nil
	}
	if f.TypeHash != t.Hash() {
		return FieldsSchemaMoved, nil
	}
	h, err := s.documentTextHash(ctx, path)
	if err != nil {
		// Unreadable text is not a claim that the extraction is stale. Saying so
		// would queue a re-extraction that cannot run.
		return FieldsCurrent, nil //nolint:nilerr // see above
	}
	if f.TextHash != h {
		return FieldsTextMoved, nil
	}
	return FieldsCurrent, nil
}

// StaleFields is one extraction that is owed a re-run, and why.
type StaleFields struct {
	Path   string      `json:"path"`
	Type   string      `json:"type"`
	Reason FieldsStale `json:"reason"`
}

// FieldsStaleness lists every MACHINE extraction that is not current, with the
// reason. A person's is never stale: it is theirs, and a schema edit does not
// make what they wrote wrong.
//
// Documents that have never been extracted are NOT here — they are
// DocumentsMissingFields, which is a different report and a different sentence
// to say to somebody.
func (s *Store) FieldsStaleness() ([]StaleFields, error) {
	rows, err := s.db.Query(
		`SELECT d.path, f.type FROM doc_fields f JOIN documents d ON d.id = f.doc_id
		  WHERE f.source <> 'person' ORDER BY d.added_at`)
	if err != nil {
		return nil, err
	}
	type row struct{ path, typ string }
	var docs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.path, &r.typ); err != nil {
			rows.Close()
			return nil, err
		}
		docs = append(docs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// The types are read ONCE. Hashing a schema per document over a corpus of
	// hundreds is the same answer computed hundreds of times.
	types, err := s.DocTypes()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]DocType, len(types))
	for _, t := range types {
		byName[t.Name] = t
	}

	ctx := context.Background()
	var out []StaleFields
	for _, r := range docs {
		f, err := s.DocumentFields(r.path)
		if err != nil || f.Empty() {
			continue
		}
		id, err := s.DocumentIdentity(r.path)
		if err != nil {
			continue
		}
		t, ok := byName[NormalizeTypeName(id.DocType)]
		if !ok {
			// The type the document resolves as is not registered — either it was
			// removed, or the document has since resolved as something else.
			why := FieldsTypeGone
			if NormalizeTypeName(id.DocType) != NormalizeTypeName(f.Type) {
				why = FieldsTypeChanged
			}
			out = append(out, StaleFields{r.path, f.Type, why})
			continue
		}
		why, err := s.fieldsStaleness(ctx, r.path, f, t)
		if err != nil {
			return nil, err
		}
		if why.Stale() {
			out = append(out, StaleFields{r.path, f.Type, why})
		}
	}
	return out, nil
}

// ExtractableMissing is every document that OWES an extraction: one that
// resolved as a registered type and has none, and one whose extraction answers
// a schema or a transcript that has since moved. A person's is never owed again.
func (s *Store) ExtractableMissing() ([]string, error) {
	missing, err := s.DocumentsMissingFields()
	if err != nil {
		return nil, err
	}
	stale, err := s.FieldsStaleness()
	if err != nil {
		return nil, err
	}
	for _, st := range stale {
		// A type that is gone cannot be re-extracted against, and a re-queue
		// would be a guaranteed no-op reading as outstanding work forever. It is
		// still REPORTED — `raglit fields --list` names it — because the record
		// is real and the person who removed the type is the one who can decide.
		if st.Reason == FieldsTypeGone {
			continue
		}
		missing = append(missing, st.Path)
	}
	return missing, nil
}

// The aggregate field query.
//
// SearchFilter.Fields is the search-side of the same data: it keeps the
// FRAGMENTS of documents whose fields qualify, so a filtered search still
// returns fragments. This is the other shape the data supports — a query that
// returns the DOCUMENTS and their field values, "every work order over $500",
// with comparison over the values that can be read as numbers. A separate
// operation on purpose: it sorts and limits over doc_fields, and its result is
// records, not ranked fragments.

// FieldOp is one constraint operator. Equality applies to any stored value;
// the comparisons apply where the stored value is numeric-coercible.
type FieldOp string

const (
	FieldEq  FieldOp = "eq"  // the stored value equals value
	FieldGt  FieldOp = "gt"  // numeric-coercible, > value
	FieldGte FieldOp = "gte" // numeric-coercible, >= value
	FieldLt  FieldOp = "lt"  // numeric-coercible, < value
	FieldLte FieldOp = "lte" // numeric-coercible, <= value
)

// FieldConstraint is one constraint on a field value. Value is the comparison
// value as the caller gives it; equality compares it to a stored string, a
// comparison parses it as a number.
type FieldConstraint struct {
	Field string
	Op    FieldOp
	Value string
}

// FieldQuery is an aggregate query over extracted document fields. The
// constraints AND; an empty set returns every extracted document, in path
// order. SortField and Limit shape the result; Dir is 'asc' or 'desc' and
// empty means asc.
type FieldQuery struct {
	Constraints []FieldConstraint
	SortField   string
	Dir         string
	Limit       int
}

// FieldDoc is one answer: a document with its extracted field values. The
// result is records, not fragments. Fields is the raw JSON of the extraction's
// fields object; the caller decodes it.
type FieldDoc struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Fields string `json:"fields"`
}

// numberCharsExpr returns the SQL expression that strips every valid number
// character (0-9, ., e, E, +, -) from expr via a chain of replace() calls.
// length(numberCharsExpr(x)) = 0 means x contains ONLY valid number
// characters. Combined with x GLOB '*[0-9]*' (at least one digit) this is the
// string half of the coercion rule: x is a number iff both hold.
//
// SQLite's CAST cannot do this alone: it reads the numeric PREFIX of a string,
// so CAST('over five hundred' AS REAL) is 0.0 and a "lte 0" constraint would
// match it, and CAST('5 apples' AS REAL) is 5.0.
func numberCharsExpr(expr string) string {
	s := expr
	for _, c := range "0123456789.eE+-" {
		s = "replace(" + s + ",'" + string(c) + "','')"
	}
	return s
}

// fieldConstraintSQL renders one constraint as a predicate over a doc_fields
// row named df, and its args. The coercion rule: a stored JSON number is
// coercible; a string is coercible iff it is spelled as a number (numberGlob);
// bool, null, object and array have json_type other than text/integer/real and
// never reach the test. A document with no extraction, a missing key, or a
// non-coercible value fails a comparison constraint — json_extract of an
// absent key is NULL, and NULL fails every comparison.
func fieldConstraintSQL(c FieldConstraint) (string, []any, error) {
	if c.Field == "" || strings.Contains(c.Field, `"`) {
		return "", nil, fmt.Errorf("raglit: field query: field %q: empty or contains a double quote", c.Field)
	}
	path := `$."` + c.Field + `"`
	switch c.Op {
	case FieldEq:
		// Only a stored JSON STRING matches, as SearchFilter.Fields decides:
		// a number in the record is not equal to its spelling, and json_type
		// keeps an object or array from equalling its own serialization.
		return `EXISTS (SELECT 1 FROM doc_fields df WHERE df.doc_id = d.id
		  AND CASE WHEN json_valid(df.fields) THEN
		        CASE WHEN json_type(df.fields, ?) = 'text' THEN json_extract(df.fields, ?) END
		      END = ?)`, []any{path, path, c.Value}, nil
	case FieldGt, FieldGte, FieldLt, FieldLte:
		op := map[FieldOp]string{FieldGt: ">", FieldGte: ">=", FieldLt: "<", FieldLte: "<="}[c.Op]
		// A stored number, or a stored string spelled as a number: the
		// numberChars check strips every valid digit/sign/decimal/exponent
		// character and the result must be empty, plus a GLOB clause to ensure
		// at least one digit is present (rejects "+", ".", "e" alone).
		p := fmt.Sprintf(`EXISTS (SELECT 1 FROM doc_fields df WHERE df.doc_id = d.id
		  AND json_valid(df.fields)
		  AND ( json_type(df.fields, ?) IN ('integer','real')
		       OR (json_type(df.fields, ?) = 'text'
		           AND length(%s) = 0
		           AND json_extract(df.fields, ?) GLOB '*[0-9]*') )
		  AND CAST(json_extract(df.fields, ?) AS REAL) `+op+` ?)`, numberCharsExpr("json_extract(df.fields, ?)"))
		return p, []any{path, path, path, path, path, c.Value}, nil
	default:
		return "", nil, fmt.Errorf("raglit: field query: unknown operator %q", c.Op)
	}
}

// FieldQueryDocs runs the aggregate field query: the documents whose extracted
// field values satisfy every constraint, with their field values, ordered by
// SortField (path order when empty) and cut at Limit. A document with no
// extraction is not in the result at all — the query is over extracted fields,
// and the empty constraint set means "every extracted document", in path
// order. A non-coercible sort value sorts last in both directions: a field
// somebody did not state, or stated as a non-number, is not part of an
// ordering by number, and mixing it in first would read as a zero.
func (s *Store) FieldQueryDocs(q FieldQuery) ([]FieldDoc, error) {
	where := ""
	var args []any
	for _, c := range q.Constraints {
		p, a, err := fieldConstraintSQL(c)
		if err != nil {
			return nil, err
		}
		if where != "" {
			where += " AND "
		}
		where += p
		args = append(args, a...)
	}
	if where != "" {
		where = " WHERE " + where
	}
	order := `ORDER BY d.path`
	if q.SortField != "" {
		if strings.Contains(q.SortField, `"`) {
			return nil, fmt.Errorf("raglit: field query: sort field %q: empty or contains a double quote", q.SortField)
		}
		dir := "ASC"
		if strings.EqualFold(q.Dir, "desc") {
			dir = "DESC"
		}
		// The sort key is the same coercion rule the comparisons use: a stored
		// number, or a stored string spelled as a number (numberChars), sorts
		// by value; everything else sorts last, in path order, in both
		// directions. `path` is bound as `?` throughout.
		path := `$."` + q.SortField + `"`
		// coer uses `?` for path 4 times. The ORDER BY uses coer twice, so 8
		// path args, plus 1 for the CAST in the value key = 9 total.
		coer := `json_valid(f.fields) AND ( json_type(f.fields, ?) IN ('integer','real')` +
			` OR (json_type(f.fields, ?) = 'text'` +
			` AND length(` + numberCharsExpr("json_extract(f.fields, ?)") + `) = 0` +
			` AND json_extract(f.fields, ?) GLOB '*[0-9]*') )`
		// The coercible flag is always ASC: coercible (0) before non-coercible
		// (1) in both directions. Only the value key uses dir.
		order = fmt.Sprintf(`ORDER BY
		  (CASE WHEN %s THEN 0 ELSE 1 END) ASC,
		  (CASE WHEN %s THEN CAST(json_extract(f.fields, ?) AS REAL) END) %s,
		  d.path`, coer, coer, dir)
		for i := 0; i < 9; i++ {
			args = append(args, path)
		}
	}
	sqlq := `SELECT d.path, f.type, f.fields FROM documents d
		  JOIN doc_fields f ON f.doc_id = d.id` + where + " " + order
	if q.Limit > 0 {
		sqlq += " LIMIT ?"
		args = append(args, q.Limit)
	}
	rows, err := s.db.Query(sqlq, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FieldDoc
	for rows.Next() {
		var d FieldDoc
		if err := rows.Scan(&d.Path, &d.Type, &d.Fields); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// owesFields reports whether a document has resolved as a registered type and
// its extraction is missing or no longer current.
//
// The chaining test: an identity job that has just established a type leaves an
// extraction owed, and it must run after that caption rather than beside it.
// Silent about the reasons it CANNOT be owed — no type, an unregistered one, a
// person's extraction — because none of those is a failure.
func (s *Store) owesFields(ctx context.Context, path string) (bool, error) {
	id, err := s.DocumentIdentity(path)
	if err != nil || strings.TrimSpace(id.DocType) == "" {
		return false, nil //nolint:nilerr // an unreadable identity is not work owed
	}
	t, err := s.DocTypeByName(id.DocType)
	if err != nil {
		return false, nil //nolint:nilerr // a type nobody registered cannot be extracted against
	}
	f, err := s.DocumentFields(path)
	if err != nil {
		return false, err
	}
	if f.ByPerson() {
		return false, nil
	}
	why, err := s.fieldsStaleness(ctx, path, f, t)
	if err != nil {
		return false, err
	}
	return why.Stale(), nil
}
