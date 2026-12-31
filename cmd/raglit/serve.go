package main

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	flag "github.com/spf13/pflag"

	"github.com/iodesystems/raglit"
)

// version is the module version Go stamped into this binary: "0.2.1" for a
// release, a pseudo-version or "devel" for a build from a checkout. It used to
// be a literal, which read "0.1.0" in the v0.2.0 release.
var version = versionFrom(readBuildInfo())

func versionFrom(bi *debug.BuildInfo) string {
	if bi == nil || bi.Main.Version == "" || bi.Main.Version == "(devel)" {
		return "devel"
	}
	return strings.TrimPrefix(bi.Main.Version, "v")
}

// runServe exposes the home's indexes as a stdio MCP server. It hosts a SET of
// named indexes (Slice G): search defaults to ALL of them (RRF-merged, each hit
// tagged with its index), ingest targets one, and index_status/list_indexes
// report across them. The search result shape stays what ragnotify.ParseHits
// consumes, so one server still drives both the explicit tool and the proactive
// (live-watch) channel — an agent scopes the watch by passing `index`.
func runServe(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	homeOf, _ := addHomeFlags(fs)
	client := addClientFlags(fs) // --daemon + --project
	shared := addSharedFlag(fs)
	defLimit := fs.IntP("limit", "n", 8, "default max results")
	manage := fs.Bool("manage", false, "also serve upload and manage_project, which change a project's indexes")
	fs.Parse(args)

	// The MCP tools proxy to the shared per-user daemon, auto-starting it if
	// none is running — so N Claude sessions are N thin clients to ONE daemon
	// (single writer + worker pool + LLM caller), not N processes fighting over
	// the same index. There is no in-process mode (USER 2026-10-30).
	durl, ns, err := client(homeOf)
	if err != nil && durl == "" {
		return err
	}
	// No project: the tools read (by scope or by name) and refuse writes.
	cv, err := readView(fs, durl, ns, err, homeOf, projectShared(homeOf, shared()...))
	if err != nil {
		return err
	}
	rt := newRestartTransport(durl)
	http.DefaultClient.Transport = rt
	s := server.NewMCPServer("raglit", version, server.WithToolHandlerMiddleware(restartNotes(rt, durl)))
	addRaglitTools(s, daemonToolHandlersFor(durl, *defLimit, cv))
	if *manage {
		addManageTools(s, durl, cv)
	}
	notifySetup(s, func() setupSummary {
		cfg, _, _ := raglit.LoadConfig(homeOf())
		sum, _ := localOrDaemonSetup(cfg, durl)
		return sum
	})
	return server.ServeStdio(s)
}

// toolHandlers is raglit's MCP tool surface, supplied as daemon proxies
// (serveclient.go).
type toolHandlers struct {
	search        server.ToolHandlerFunc
	fetch         server.ToolHandlerFunc
	searchFigures server.ToolHandlerFunc
	ingest        server.ToolHandlerFunc
	status        server.ToolHandlerFunc
	listIndexes   server.ToolHandlerFunc
	listDocuments server.ToolHandlerFunc
	getDocument   server.ToolHandlerFunc
	getFields     server.ToolHandlerFunc
	queryFields   server.ToolHandlerFunc
	ocr           server.ToolHandlerFunc
	manageIndex   server.ToolHandlerFunc
	forget        server.ToolHandlerFunc
	branchList    server.ToolHandlerFunc
	branchDiff    server.ToolHandlerFunc
	cite          server.ToolHandlerFunc
}

// addRaglitTools registers the tool definitions once, backed by the given
// handlers. One tool contract, either backing.
func addRaglitTools(s *server.MCPServer, h toolHandlers) {
	if h.manageIndex != nil {
		s.AddTool(manageIndexTool(), h.manageIndex)
	}
	s.AddTool(
		mcp.NewTool("search",
			mcp.WithDescription(
				"Search the document index(es). Returns ranked fragments as JSON "+
					"{hits:[{index,doc_id,title,page,snippet,rel,origin,similarity,summary}],results:[{id,title,url,metadata}],caveats:[...]}, "+
					"`results` mirrors `hits` one-to-one in the search+fetch convention "+
					"(id is index:doc_id, url fetches the document). "+
					"best first. `similarity` is the raw cosine when the vector side ranked "+
					"the hit (use it for a fixed cut-off). A hit "+
					"with origin=\"identity\" is the document's GENERATED caption/summary, and one "+
					"with origin=\"fields\" is its document type's schema filled out FROM it — "+
					"both are a model's reading, so use them to find the document and cite the "+
					"document, never them (get_fields returns the whole record). `caveats` is a "+
					"deduplicated list of caveats that apply to one or more hits. When hits are "+
					"empty, the response carries a \"covers\" digest per index — {index, path, "+
					"documents, kinds, content, roles}, counted from the documents themselves and "+
					"scoped to the same `path` as the search — so you can tell the topic is ABSENT "+
					"from this corpus rather than re-querying. `index` selects one index or a "+
					"comma-separated set; omit it to search ALL (results merged with reciprocal-rank "+
					"fusion, each hit tagged by index). Searching a BRANCH also searches its "+
					"sibling branches you can read; pass siblings=false to search it alone."),
			mcp.WithString("query", mcp.Required(), mcp.Description("natural-language or keyword query")),
			mcp.WithString("mode", mcp.Enum("bm25", "vec", "hybrid"), mcp.Description(
				"bm25 = exact words; vec = by meaning (embedding cosine); hybrid = both, rank-fused. "+
					"Default: hybrid on an index with embeddings (list_indexes `meaning`), else bm25. "+
					"vec/hybrid on a server with no embedding model is an error.")),
			mcp.WithBoolean("siblings", mcp.Description("also search a branch's readable sibling branches (default true)")),
			mcp.WithString("index", mcp.Description("index name, or comma-separated names; empty = all")),
			mcp.WithString("path", mcp.Description("constrain to documents whose path starts with this prefix (a subtree; use a trailing / for a clean directory)")),
			mcp.WithNumber("limit", mcp.Description("max results (default 8)")),
			mcp.WithOutputSchema[searchOutSchema](),
			mcp.WithReadOnlyHintAnnotation(true),
		),
		h.search,
	)
	s.AddTool(
		mcp.NewTool("fetch",
			mcp.WithDescription(
				"Fetch one document by the `id` a search `results` entry carries "+
					"(<index>:<doc_id>), as JSON {id,title,text,url,metadata}. "+
					"Read-only: it returns the document's indexed text and writes "+
					"nothing. `url` fetches the same document again. Pass `index` "+
					"only when `id` is a bare document path."),
			mcp.WithString("id", mcp.Required(), mcp.Description("hit id from search results (<index>:<doc_id>), or a document path when `index` is given")),
			mcp.WithString("index", mcp.Description("index name; only when `id` is a bare document path")),
			mcp.WithOutputSchema[fetchOutSchema](),
			mcp.WithReadOnlyHintAnnotation(true),
		),
		h.fetch,
	)
	s.AddTool(
		mcp.NewTool("search_figures",
			mcp.WithDescription(
				"Semantic search over FIGURES (diagrams/charts/tables the VLM described while "+
					"OCR'ing). Returns ranked figures as JSON {figures:[{index,media_id,path,title,"+
					"page,description,image_path,fragment_id,score}]}, best first. Each figure is "+
					"embedded by its description (or its image, when an image embedder is configured). "+
					"Needs an --embed'd index. `index` selects one/comma-separated set; omit = all."),
			mcp.WithString("query", mcp.Required(), mcp.Description("natural-language query about a figure's content")),
			mcp.WithString("index", mcp.Description("index name, or comma-separated names; empty = all")),
			mcp.WithString("path", mcp.Description("constrain to documents whose path starts with this prefix (a subtree)")),
			mcp.WithNumber("limit", mcp.Description("max results (default 8)")),
		),
		h.searchFigures,
	)
	s.AddTool(
		mcp.NewTool("ingest",
			mcp.WithDescription(
				"Queue a URL for LAZY ingestion into an index (returns a job id; a background "+
					"worker fetches + segments + indexes it). file://<path> or http(s)://... ; "+
					"PDFs are OCR'd when a vision model is configured. `index` names the target "+
					"index (default \"default\", created if new). Poll index_status."),
			mcp.WithString("url", mcp.Description("file://<path> or http(s)://<url>; give url or paths")),
			mcp.WithArray("paths", mcp.WithStringItems(), mcp.Description(
				"many at once: file paths, directories (walked) or file:// URLs. Returns "+
					"{index, queued, job_ids, ignored, missing} instead of one job")),
			mcp.WithString("index", mcp.Description("target index (default \"default\")")),
			mcp.WithString("title", mcp.Description("optional document title")),
			mcp.WithBoolean("explain", mcp.Description(
				"pre-flight: report what the ingest WOULD do (kind, lane, fragmenter, "+
					"embedder, identity, index, doc identity, hash short-circuit) without "+
					"writing anything")),
			mcp.WithBoolean("analyze", mcp.Description(
				"post-hoc: dump what is already STORED for the target — fragments as "+
					"stored (text, ord, page, page_spans, origin) plus the identity "+
					"caption/summary and the origin='identity' fragment. The target must "+
					"be in the index. Mutually exclusive with explain")),
		),
		h.ingest,
	)
	if h.forget != nil {
		s.AddTool(forgetTool(), h.forget)
	}
	s.AddTool(
		mcp.NewTool("index_status",
			mcp.WithDescription(
				"Report index + ingest-queue status as JSON: documents/fragments, "+
					"done/running/pending/failed job counts, a recent rate (jobs/min), and "+
					"pending items each with an ETA. `index` selects one; omit to aggregate all."),
			mcp.WithString("index", mcp.Description("index name; empty = aggregate all")),
		),
		h.status,
	)
	s.AddTool(
		mcp.NewTool("get_fields",
			mcp.WithDescription(
				"Get a document's EXTRACTED FIELDS as JSON {index,path,type,fields,source,model}. "+
					"An index may register document TYPES — receipts, work orders, lab reports, "+
					"whatever that corpus is made of — each with a schema; a document that "+
					"resolves as one has that schema filled out from its text. `fields` is the "+
					"filled-out record. It is a model's READING of the document, not the "+
					"document's own words: cite the document, not this. A document that is not "+
					"one of the index's types returns type=\"\" and no fields, which is the "+
					"normal case rather than an error. `path` is a document path (the doc_id "+
					"from a search hit) or a unique filename substring."),
			mcp.WithString("path", mcp.Required(), mcp.Description("document path, or a unique filename substring")),
			mcp.WithString("index", mcp.Description("index name; empty = the default index")),
		),
		h.getFields,
	)
	s.AddTool(
		mcp.NewTool("query_fields",
			mcp.WithDescription(
				"Query extracted document fields as a RECORDS query (not a fragment search): "+
					"constraints on field values select documents, and the result is the matching "+
					"documents with their field values. Equality (eq) applies to any stored value; "+
					"comparisons (gt, gte, lt, lte) apply where the stored value is "+
					"numeric-coercible. `constraints` is a JSON array of {field, op, value} objects; "+
					"constraints AND, and an empty array returns every extracted document in path "+
					"order. `sort` orders by a field value (non-coercible values sort last); `dir` "+
					"is asc (default) or desc; `limit` caps the result. "+
					"Returns {documents:[{path, type, fields}]} where fields is the extracted JSON record."),
			mcp.WithString("constraints", mcp.Description(
				`JSON array of constraints, e.g. [{"field":"total","op":"gt","value":"500"}]. `+
					`op is one of eq|gt|gte|lt|lte. An empty array returns every extracted document.`)),
			mcp.WithString("sort", mcp.Description("field to order the result by; empty = path order")),
			mcp.WithString("dir", mcp.Description("asc (default) | desc")),
			mcp.WithNumber("limit", mcp.Description("at most this many documents; 0 = all")),
			mcp.WithString("index", mcp.Description("index name; empty = the default index")),
		),
		h.queryFields,
	)
	s.AddTool(
		mcp.NewTool("list_indexes",
			mcp.WithDescription(
				"List the available indexes with their document/fragment counts and what each one "+
					"HOLDS: {name, documents, fragments, about, kinds, content, roles}. `kinds`, "+
					"`content` and `roles` are counted from the documents themselves — [{tag,count}], "+
					"most common first. `about` is a model's paragraph written from the documents' "+
					"generated captions, so it is a paraphrase of a paraphrase: use it to CHOOSE an "+
					"index, never to state what the corpus contains. `about_stale` marks one written "+
					"when the index held materially fewer documents."),
		),
		h.listIndexes,
	)
	s.AddTool(
		mcp.NewTool("list_documents",
			mcp.WithDescription(
				"List indexed documents (filenames/paths) with their fragment/page counts as JSON "+
					"{documents:[{index,path,title,fragments,pages,vision,frag_mode}]}. `name` filters to documents "+
					"whose path or title contains that substring (case-insensitive). `index` selects one "+
					"index or a comma-separated set; omit to list across ALL. Use this to find a document, "+
					"then get_document to read its text."),
			mcp.WithString("name", mcp.Description("case-insensitive substring filter over path/title; empty = all")),
			mcp.WithString("index", mcp.Description("index name, or comma-separated names; empty = all")),
		),
		h.listDocuments,
	)
	s.AddTool(
		mcp.NewTool("get_document",
			mcp.WithDescription(
				"Get a document's indexed TEXT (reassembled from fragments in page order) as JSON "+
					"{index,path,title,pages:[{page,text}],text,truncated}. `path` is a document path "+
					"(the doc_id from a search hit) OR a unique filename substring — ambiguous matches "+
					"return an error listing the candidates. Optional `page` (single) or `from`/`to` "+
					"(inclusive page range); `max_chars` caps the WHOLE response — `text` and the "+
					"`pages` array are cut at the same offset, so it bounds what you take back. "+
					"`offset` starts `text` at a character offset into the page-range text, to page "+
					"into a long single-page document without re-fetching the head. `query` returns "+
					"only the fragments of this document whose text contains it, in document order — "+
					"where a term appears, without the full text. `index` restricts the lookup; "+
					"omit to resolve across all indexes. Omit `offset` and `query` for the plain read."),
			mcp.WithString("path", mcp.Required(), mcp.Description("document path or a unique filename substring")),
			mcp.WithNumber("page", mcp.Description("single page to return (overrides from/to)")),
			mcp.WithNumber("from", mcp.Description("first page of an inclusive range")),
			mcp.WithNumber("to", mcp.Description("last page of an inclusive range")),
			mcp.WithNumber("max_chars", mcp.Description("cap on the returned text, pages included (0 = uncapped)")),
			mcp.WithNumber("offset", mcp.Description("start `text` at this character offset into the page-range text (0 = from the start)")),
			mcp.WithString("query", mcp.Description("return only this document's fragments whose text contains this (case-insensitive), in document order; empty = no filter")),
			mcp.WithString("index", mcp.Description("restrict lookup to this index (or comma-separated set); empty = all")),
		),
		h.getDocument,
	)
	// ocr tool: any document → paged text, via the format router (extract.go).
	// A PDF uses its text layer where present and OCRs the scanned pages; office/
	// markup goes through pandoc; images run the OCR cascade; text is read. Useful
	// even with no vision model (text-layer / pandoc / plain paths).
	s.AddTool(
		mcp.NewTool("ocr",
			mcp.WithDescription(
				"Extract a document to paged text. Give `path` (file://… or a local path) OR "+
					"base64 `data` (+ optional `mime`). Handles PDF (text layer where present, "+
					"OCR the scanned pages), office/markup (docx, odt, epub, html, pptx via "+
					"pandoc), images (OCR), and plain text. Returns JSON "+
					"{pages:[{page,text,engine}], engines:{<engine>:count}} where engine is "+
					"\"text\" (text layer / pandoc / plain), the cheap OCR engine's name, or "+
					"\"vision\". Owns format detection + extraction — the caller just sends bytes."),
			mcp.WithString("path", mcp.Description("file://<path> or a local path to a document")),
			mcp.WithString("data", mcp.Description("base64-encoded document bytes (alternative to path)")),
			mcp.WithString("mime", mcp.Description("content type hint, e.g. application/pdf, image/png, or a docx type")),
		),
		h.ocr,
	)
	if h.branchList != nil {
		s.AddTool(
			mcp.NewTool("branch_list",
				mcp.WithDescription(
					"List the BRANCH indexes (read-only; changes nothing). Each entry is "+
						"{name, parent, created_at, last_accessed_at, documents} where documents is "+
						"the branch's OWN local diff count, not the overlaid total. `index` restricts "+
						"the list to the branches of that parent index; omit it for all readable "+
						"branches. An index with no branches returns an empty list, not an error."),
				mcp.WithString("index", mcp.Description("parent index whose branches to list; empty = all readable branches")),
			),
			h.branchList,
		)
	}
	if h.branchDiff != nil {
		s.AddTool(
			mcp.NewTool("branch_diff",
				mcp.WithDescription(
					"What a branch index changed against its parent (read-only; changes nothing). "+
						"Returns {name, parent, changes:[{path, change, title}]} where change is "+
						"\"added\" (new on the branch), \"changed\" (a different copy), \"same\" (a "+
						"byte-identical copy) or \"deleted\" (removed in the branch). `branch` names "+
						"the branch index."),
				mcp.WithString("branch", mcp.Required(), mcp.Description("branch index name")),
			),
			h.branchDiff,
		)
	}
	if h.cite != nil {
		s.AddTool(
			mcp.NewTool("cite",
				mcp.WithDescription(
					"Record that the answer you are writing CITED a document. The document id "+
						"(`doc_id`) is the one a search hit carries — cite the document, not a "+
						"fragment. `index` is the index the hit came from; `session` is the "+
						"session that ran the search, so the quality log can join the citation "+
						"back to the originating search. Returns {recorded: true, doc_id: ...}."),
				mcp.WithString("doc_id", mcp.Required(), mcp.Description("document path (the doc_id from a search hit)")),
				mcp.WithString("index", mcp.Description("index name; empty = the default index")),
				mcp.WithString("session", mcp.Description("session id that ran the search; empty = no session")),
				mcp.WithOutputSchema[citeOutSchema](),
				mcp.WithReadOnlyHintAnnotation(false),
			),
			h.cite,
		)
	}
}

// citeOutSchema is the output shape of the cite tool: a boolean confirming the
// citation was recorded in the quality log, and the document id it names.
type citeOutSchema struct {
	Recorded bool   `json:"recorded"`
	DocID    string `json:"doc_id"`
}

// searchOutSchema is the output shape of the search tool, as rendered by
// trimSearchHits: ranked hits next to the search+fetch convention's results
// (mirroring hits one-to-one), plus the indexes searched and, when hits are
// empty, a covers digest per index. caveats/skipped/facets appear only when
// the search produced them.
type searchOutSchema struct {
	Hits     []searchHitOutSchema    `json:"hits"`
	Results  []searchResultOutSchema `json:"results"`
	Searched []string                `json:"searched,omitempty"`
	Caveats  []string                `json:"caveats,omitempty"`
	Covers   []raglit.IndexDigest    `json:"covers,omitempty"`
	Skipped  []string                `json:"skipped,omitempty"`
	Facets   []raglit.Facet          `json:"facets,omitempty"`
}

// searchHitOutSchema is one ranked fragment in a search response.
type searchHitOutSchema struct {
	Index      string   `json:"index"`
	DocID      string   `json:"doc_id"`
	Title      string   `json:"title"`
	Page       int      `json:"page"`
	Snippet    string   `json:"snippet"`
	Origin     string   `json:"origin,omitempty"`
	Rel        string   `json:"rel"`
	Similarity *float64 `json:"similarity,omitempty"`
	Summary    string   `json:"summary,omitempty"`
}

// searchResultOutSchema is one entry of the search+fetch convention's
// results: id fetches the document via the fetch tool. Metadata preserves
// origin and trust so a model's reading is not shown as the record by a
// client that reads only results.
type searchResultOutSchema struct {
	ID       string                        `json:"id"`
	Title    string                        `json:"title"`
	URL      string                        `json:"url"`
	Metadata searchResultMetadataOutSchema `json:"metadata"`
}

// searchResultMetadataOutSchema is the metadata carried by a search result.
type searchResultMetadataOutSchema struct {
	Index  string           `json:"index"`
	DocID  string           `json:"doc_id"`
	Page   int              `json:"page,omitempty"`
	Origin string           `json:"origin,omitempty"`
	Trust  *raglit.HitTrust `json:"trust,omitempty"`
}

// fetchOutSchema is the output shape of the fetch tool: the document's
// indexed text, as returned read-only by the daemon fetch endpoint.
type fetchOutSchema struct {
	ID       string                 `json:"id"`
	Title    string                 `json:"title"`
	Text     string                 `json:"text"`
	URL      string                 `json:"url"`
	Metadata fetchMetadataOutSchema `json:"metadata"`
}

// fetchMetadataOutSchema is the metadata carried by a fetch response.
type fetchMetadataOutSchema struct {
	Index     string `json:"index"`
	DocID     string `json:"doc_id"`
	Rel       string `json:"rel,omitempty"`
	Pages     int    `json:"pages"`
	Truncated bool   `json:"truncated,omitempty"`
}

// selectIndexes resolves the `index` argument to a concrete set of names: empty
// → all; else the comma-separated list. A member ending in "*" is a prefix
// wildcard, expanded against the existing indexes — clients pass "<project>__*"
// to scope "all" to their own namespace. "@cwd:DIR" is the indexes a search
// from DIR reads when it names none (index scopes, Registry.ScopedFor). A bare
// name that is not an index but is the local name of exactly one namespaced
// index ("notes" → "proj__notes") is that index: a client with no project names
// indexes that way. Other names pass through (an unknown one is opened empty →
// no hits).
func selectIndexes(ctx context.Context, reg *raglit.Registry, arg string) []string {
	arg = strings.TrimSpace(arg)
	if arg == "" || arg == "all" {
		return reg.Names()
	}
	var out []string
	for _, n := range strings.Split(arg, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if dir, ok := strings.CutPrefix(n, "@cwd:"); ok {
			out = append(out, reg.ScopedFor(ctx, dir)...)
			continue
		}
		if prefix, ok := strings.CutSuffix(n, "*"); ok {
			for _, nm := range reg.Names() {
				if strings.HasPrefix(nm, prefix) {
					out = append(out, nm)
				}
			}
			continue
		}
		out = append(out, uniqueLocal(reg.Names(), n))
	}
	return out
}

// uniqueLocal maps a bare name to the one index whose local part it is, when
// the name is not itself an index and exactly one such index exists.
func uniqueLocal(names []string, n string) string {
	if strings.Contains(n, nsSep) {
		return n
	}
	var match string
	for _, nm := range names {
		// "default" is always listed, so it is no evidence of an index.
		if nm == n && n != "default" {
			return n
		}
		if strings.HasSuffix(nm, nsSep+n) {
			if match != "" {
				return n // ambiguous: leave it, it matches nothing
			}
			match = nm
		}
	}
	if match == "" {
		return n
	}
	return match
}

// coversTopTags is how much of an index's vocabulary an empty search reports:
// enough to recognise the corpus, short enough that it is not itself a wall of
// text where a result list was expected.
const coversTopTags = 10

// coversFor is the digest attached to a search that found nothing, scoped to
// the same indexes and the same subtree the search was.
//
// Shared by the two backings (this server and the daemon's HTTP search), for
// the same reason the tool definitions are: an agent must not get a different
// answer for having reached raglit through the daemon, which is the DEFAULT
// path and was the one this was missing from.
func coversFor(reg *raglit.Registry, names []string, path string) []raglit.IndexDigest {
	var covers []raglit.IndexDigest
	for _, name := range names {
		st, err := reg.Existing(name) // a digest is a read: never create
		if err != nil {
			continue
		}
		d, err := st.IndexDigestFor(path, coversTopTags)
		if err != nil || d.Empty() {
			continue
		}
		d.Name = name
		// The schemaed documents too: an empty search for an invoice number in a
		// corpus that holds no invoices is answered by saying which types it DOES
		// hold, and that is not derivable from the tag histogram.
		d.Types, _ = st.FieldsCoverage()
		covers = append(covers, d)
	}
	return covers
}

// taggedFigure is a figure hit tagged with the index it came from.
type taggedFigure struct {
	Index string `json:"index"`
	raglit.FigureHit
}

// indexedHit pairs a hit with the index it came from.
type indexedHit struct {
	index string
	hit   raglit.Hit
}

// rrfMerge fuses the per-index ranked lists into one, reciprocal-rank fusion
// (scale-free, so cross-index scores needn't be comparable), best first.
func rrfMerge(lists map[string][]raglit.Hit, limit int) []indexedHit {
	const k = 60.0
	type acc struct {
		ih    indexedHit
		score float64
	}
	m := map[string]*acc{}
	for idx, hits := range lists {
		for rank, h := range hits {
			// Path too: a branch's list holds rows from its own database and its
			// parent's, and fragment ids collide across databases.
			key := fmt.Sprintf("%s\x00%s\x00%d", idx, h.Path, h.ID)
			a := m[key]
			if a == nil {
				a = &acc{ih: indexedHit{idx, h}}
				m[key] = a
			}
			a.score += 1.0 / (k + float64(rank))
		}
	}
	out := make([]*acc, 0, len(m))
	for _, a := range m {
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].score > out[j].score })
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]indexedHit, len(out))
	for i, a := range out {
		res[i] = a.ih
	}
	return res
}

// taggedHits renders merged hits in the ragnotify.ParseHits shape, plus an
// `index` tag per hit.
func taggedHits(hits []indexedHit) any {
	type outHit struct {
		Index   string  `json:"index"`
		DocID   string  `json:"doc_id"`
		Title   string  `json:"title"`
		Page    int     `json:"page"`
		Score   float64 `json:"score"`
		Snippet string  `json:"snippet"`
		// Origin marks a hit on GENERATED text — the document's caption and
		// summary (identity.go), not its own words. It ranks in the same list
		// because that is what makes a badly named document findable, and it is
		// labelled because an agent quoting it would be quoting a paraphrase.
		Origin string `json:"origin,omitempty"`
		// Caveat is the one line an agent must not miss before quoting: this text
		// is a model's account of a picture, or how it was read was never
		// recorded. Empty for an ordinary transcription — a caveat on every row
		// is a caveat on none.
		//
		// Origin cannot carry this. It marks a fragment only when EVERY page it
		// touches is ≥90% description, so a survey sheet measured at 88% — whose
		// whole indexed text is a model's account of a map, down to which
		// annotation arrow is which colour — arrives with Origin empty and reads
		// as the record.
		Caveat string `json:"caveat,omitempty"`
		// Trust is the same fact structured: method, level, described %, and the
		// per-facet confidences. A facet that is absent is NOT claimed.
		Trust *raglit.HitTrust `json:"trust,omitempty"`
		// Refs are the cited source passages for an origin='question' hit:
		// all of them, with quotes — Caveat names only the first. Nil otherwise.
		Refs []raglit.QuestionRef `json:"refs,omitempty"`
		// Similarity, MatchedTerms, QueryTerms: see hitRow.
		Similarity   *float64 `json:"similarity,omitempty"`
		MatchedTerms []string `json:"matched_terms"`
		QueryTerms   int      `json:"query_terms"`
	}
	out := struct {
		Hits []outHit `json:"hits"`
	}{Hits: []outHit{}}
	for _, ih := range hits {
		h := ih.hit
		title := h.Title
		if title == "" {
			title = h.Path
		}
		out.Hits = append(out.Hits, outHit{
			Index: ih.index, DocID: h.Path, Title: title, Page: h.Page,
			Score: h.Score, Snippet: clip(oneLine(h.Text), 300), Origin: h.Origin,
			Caveat: h.Caveat(), Trust: h.Trust, Refs: h.Refs,
			Similarity: h.Similarity, MatchedTerms: h.Matched, QueryTerms: h.QueryTerms,
		})
	}
	return out
}
