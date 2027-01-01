package raglit

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/iodesystems/agentkit/llm"
)

// ModelRole is one model a worker calls: where it is served, the key for it,
// and the model id. Model empty → the role is off.
type ModelRole struct {
	BaseURL string
	APIKey  string
	Model   string
}

// Models is everything NewWorker needs to know about the models and the
// ingest settings. Plain data: it does not read a Home, a config file or
// flags. raglit fills it from config.json and its flags; an embedder of the
// library fills it from its own config.
type Models struct {
	// Vision reads page images (OCR). Empty Model → scans and images are read by
	// the local engine alone (tesseract or OCR.CheapEngine), or fail as
	// unreadable when there is none.
	Vision ModelRole
	// Segment splits transcribed text into fragments. Empty Model → the vision
	// model; empty BaseURL → the vision endpoint.
	Segment ModelRole
	// Embed makes vectors. NewWorker probes it for its input limit; the
	// embedder itself is set on the Store or Registry, built by Models.Embedder.
	Embed ModelRole
	// Audio is the speech-to-text model. Empty Model → audio jobs fail with a
	// clear message.
	Audio ModelRole
	// Identity captions each ingested document (identity.go). Empty Model →
	// identity is off. Empty BaseURL → the segment endpoint.
	Identity ModelRole
	// OCR selects and tunes the cheap first-pass engine, and its default
	// strategy supplies the resolution policy.
	OCR OCRConfig
	// OCRStrategyName, OCRStrategyRender and OCRStrategyResolved carry the
	// strategy the host resolved for THIS worker's index
	// (Config.StrategyFor(index)): the name as written (per-index choice,
	// else the project default, else "") and that strategy's Render policy.
	// NewWorker attaches the cheap OCR with OCRStrategyRender and records
	// OCRStrategyName on the OCR. Resolved distinguishes "the host resolved,
	// possibly to the zero strategy (an unknown name degrades to zero)"
	// from "the host did not resolve" — the latter keeps the old behaviour
	// of resolving the project default from OCRConfig alone.
	OCRStrategyName     string
	OCRStrategyRender   RenderPolicy
	OCRStrategyResolved bool
	// Strategy is the full read-policy block the host resolved for this
	// worker's index (Config.StrategyFor(index)): Descend, Tile, Hint,
	// budgets, AutoDescend, When clauses and Render — not just the Render
	// policy OCRStrategyRender carries for the cheap engine. NewWorker
	// puts it on Worker.Strategy, where the ingest page-read decides
	// whether a flagged page descends. The zero block is a no-op: no
	// descent, no tiling, today's single read. StrategyResolved
	// distinguishes "the host resolved, possibly to the zero block (an
	// unknown name degrades to zero)" from "the host did not resolve" —
	// the latter keeps the old behaviour of resolving the project
	// default from OCRConfig alone.
	Strategy         StrategyConfig
	StrategyResolved bool
	// Fragmenter parameters. Zero → the defaults (ResolveFragParams).
	FragWindow, FragStride, FragFloor int
	// CodeCeiling caps a code/section fragment in characters, below the embed
	// limit (0 → unset: up to the embed limit, the window when that is unknown).
	CodeCeiling int
	// Configured input limits. Zero → probed from the endpoint and cached on
	// the index.
	EmbedLimitChars, EmbedLimitTokens, SegmentInputLimitTokens int
	// Channels is the per-model admission registry (modelchan.go). Required:
	// NewWorker and Identifier panic on nil. Model capacity is a property of the
	// SERVER, so build one registry for the process with NewChannels, set its
	// Max (the per-model channel ceiling, config model_channel_max), and pass it
	// to every index's worker. A registry per worker would split one server's
	// capacity between controllers that each learn it alone.
	Channels *Channels
	// OnUsage, when set, is called once per completed model response with the
	// role ("vision", "segment", "identity", "embed"), that role's model id,
	// the token count, and a flag saying whether that count is an estimate.
	// A host can total or cap spend per role and treat estimated and
	// endpoint-reported counts separately. It runs on the calling goroutine
	// of the request, possibly from many at once: it must be safe for
	// concurrent use and must not block. An OnUsage already on a client is
	// chained, not replaced. nil → no change.
	//
	// estimated is true only for the "embed" role: agentkit's Client.Embed
	// discards the response's usage, so UsageVector reports ceil(bytes/4) of
	// input. Code often runs below four bytes per token, so the estimate can
	// be low. Every other role reports the count the endpoint returned and
	// passes estimated=false.
	//
	// Coverage: the four roles above only. STT, image embed and the OCR engine
	// use plain HTTP clients and do not report usage. "embed" reports only
	// through an Embedder from Models.Embedder (or a client wrapped with
	// UsageVector): set that one on the Store or Registry. The embed limit
	// probes NewWorker makes do not report.
	OnUsage func(role, model string, u llm.Usage, estimated bool)
	// Code cuts source files at their declarations and Markdown at its
	// headings (KindCode, codesegment.go). nil → both are read into windows,
	// as before. Its Runtime() is in the KindCode pool key (poolRecipe).
	Code CodeSegmenter
	// Configure, when set, is called once on every llm.Client NewWorker,
	// Embedder and Identifier build, right after the client is built and before
	// raglit sets its own hooks (OnUsage, OnRetry) on it. role is "vision",
	// "segment", "identity" or "embed". A host uses it to set Client.Header
	// (agentkit sends it on chat, embed and probe requests) or any other field.
	// Audio is not a role here: STT uses a plain HTTP client, not an llm.Client.
	// Configure runs on the building goroutine; c is not yet shared. nil → no-op.
	Configure func(role string, c *llm.Client)
}

// client builds the llm.Client for one role and passes it through Configure.
func (m Models) client(role string, r ModelRole) *llm.Client {
	c := ingestClient(r)
	if m.Configure != nil {
		m.Configure(role, c)
	}
	return c
}

// probeHost is the host of a base URL, for log lines: never the path or a key.
func probeHost(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "unknown host"
}

// hostProber carries the endpoint host to ChatInputLimitTokens for its log line.
type hostProber struct {
	ContextProber
	host string
}

func (h hostProber) ProbeHost() string { return h.host }

// usageHook points c.OnUsage at m.OnUsage for one role, after any hook the
// client already has. No-op when m.OnUsage is nil. Reports estimated=false:
// the count comes from the endpoint's response.
func (m Models) usageHook(c *llm.Client, role, model string) {
	if m.OnUsage == nil {
		return
	}
	prev, on := c.OnUsage, m.OnUsage
	c.OnUsage = func(u llm.Usage) {
		if prev != nil {
			prev(u)
		}
		on(role, model, u, false)
	}
}

// UsageVector wraps an embedding client so each successful call reports to
// m.OnUsage as role "embed" with estimated=true. Returns inner unchanged
// when OnUsage is nil.
//
// The token count is an estimate (see Models.OnUsage): ceil(bytes/4) over the
// inputs sent. The model id is the one the call names, else m.Embed.Model.
func (m Models) UsageVector(inner VectorClient) VectorClient {
	if inner == nil || m.OnUsage == nil {
		return inner
	}
	return &usageVector{inner: inner, on: m.OnUsage, model: m.Embed.Model}
}

type usageVector struct {
	inner VectorClient
	on    func(role, model string, u llm.Usage, estimated bool)
	model string
}

func (v *usageVector) Embed(ctx context.Context, model string, input []string) ([][]float32, error) {
	out, err := v.inner.Embed(ctx, model, input)
	if err != nil {
		return out, err
	}
	bytes := 0
	for _, s := range input {
		bytes += len(s)
	}
	n := (bytes + 3) / 4
	if model == "" {
		model = v.model
	}
	v.on("embed", model, llm.Usage{PromptTokens: n, TotalTokens: n}, true)
	return out, nil
}

// IngestRetry5xxAttempts rides out an upstream episode of roughly two minutes.
// With exponential backoff capped at 30s the schedule is about
// 1+2+4+8+16+30+30+30s; RetryBudget still stops it after that.
//
// Ingest is a BATCH, not a chat turn, and agentkit's default 5xx cap of five
// attempts is tuned for the latter. A 33-page document is ~33 requests, so
// one upstream blip outlasting ~15s of backoff kills the whole document —
// measured on a real corpus, nothing over 20 pages ever completed.
//
// The wall clock is still bounded by RetryBudget, which is the guard that
// should bind here. Raising attempts trades a longer wait on a sick upstream
// for finishing the document, which for a transcription backlog is the right
// trade: the alternative is not "fail fast", it is "re-read 30 pages".
const IngestRetry5xxAttempts = 9

// ingestClient is a model client with the batch retry policy above. Every
// client NewWorker builds uses it: a segmentation or a caption that gives up
// mid-document costs the same re-read a failed page does, and the embedder
// was once the one client built without it, which is why its failures logged
// a different retry cap than the OCR client and sent an investigation down the
// wrong path.
func ingestClient(r ModelRole) *llm.Client {
	c := llm.NewClient(r.BaseURL, r.APIKey, r.Model)
	c.Retry5xxAttempts = IngestRetry5xxAttempts
	return c
}

// gate wraps a chat client in its model's admission channel and routes the
// client's backpressure into the controller.
//
// Both halves in one call on purpose. A client gated without the 429 hook can
// only ever grow — it would widen until the server rejected it and never learn
// why — and a hook without the gate has nothing to act on. Any tally already on
// the client is chained, not replaced: what a job had to survive is what the
// health report reads.
func gate(chans *Channels, c *llm.Client, model string) Chatter {
	c.OnRetry = chans.Observe(model, c.OnRetry)
	return chans.Gate(c, model)
}

// channels is the shared registry. No default: a fresh one here would be the
// split capacity the Channels field warns about, and it would also drop the
// caller's Max without a word.
func (m Models) channels() *Channels {
	if m.Channels == nil {
		panic("raglit: Models.Channels is nil; pass the process's shared registry (NewChannels)")
	}
	return m.Channels
}

// Embedder builds the embedder for ingest and search: the batch retry policy,
// the embed model's admission channel with its 429 hook, and the OnUsage
// report as role "embed". nil when no Embed model is set. m.Channels must be
// set. Set the result on the Store (SetEmbedder) or the Registry.
func (m Models) Embedder() *Embedder {
	if m.Embed.Model == "" {
		return nil
	}
	chans := m.channels()
	c := m.client("embed", m.Embed)
	c.OnRetry = chans.Observe(m.Embed.Model, c.OnRetry)
	return NewEmbedder(m.UsageVector(chans.GateVector(c, m.Embed.Model)), m.Embed.Model)
}

// segmentRole is the segmenter's role with its fallbacks filled.
func (m Models) segmentRole() ModelRole {
	r := m.Segment
	if r.Model == "" {
		r.Model = m.Vision.Model
	}
	if r.BaseURL == "" {
		r.BaseURL, r.APIKey = m.Vision.BaseURL, m.Vision.APIKey
	}
	return r
}

// Identifier builds the document-identity model client, or returns nil when
// identity is off (no Identity model). m.Channels must be set.
//
// Same batch retry policy as the rest of ingest: this call happens at the end of
// a document that may have cost thirty OCR requests, and losing the caption to a
// transient 502 wastes the one moment the whole transcript is in hand.
func (m Models) Identifier() *Identifier {
	chans := m.channels()
	r := m.Identity
	if r.Model == "" {
		return nil
	}
	if r.BaseURL == "" {
		seg := m.segmentRole()
		r.BaseURL, r.APIKey = seg.BaseURL, seg.APIKey
	}
	c := m.client("identity", r)
	m.usageHook(c, "identity", r.Model)
	return NewIdentifier(gate(chans, c, r.Model), r.Model)
}

// AttachCheapOCR enables the cascade's cheap first-pass engine on an OCR, with
// render as the resolution policy. An error is a misconfigured engine; the OCR
// is then left VLM-only, and the caller should report it rather than fail — a
// bad OCR knob must not break ingestion.
func AttachCheapOCR(ocr *OCR, oc OCRConfig, render RenderPolicy) error {
	if ocr == nil {
		return nil
	}
	ocr.DescribeFigures = oc.DescribeFigures
	// Set before the engine build and outside the eng != nil guard, because
	// BaseDPI governs even when nothing can measure glyph height — that is the
	// branch renderDPIFor takes with a nil engine.
	ocr.Render = render
	eng, err := BuildPageEngine(oc)
	if err != nil {
		return err
	}
	if eng != nil {
		ocr.Cheap = eng
		ocr.Gate = oc.Gibberish
		ocr.Assist = strings.EqualFold(strings.TrimSpace(oc.Mode), "assist")
	}
	return nil
}

// resolvedOCRStrategy is the (name, Render policy) NewWorker attaches the
// cheap OCR with: the host's per-index resolution when it made one, else
// the project default resolved from OCRConfig alone — today's behaviour
// for a caller that never resolves per index.
func (m Models) resolvedOCRStrategy() (string, RenderPolicy) {
	if m.OCRStrategyResolved {
		return m.OCRStrategyName, m.OCRStrategyRender
	}
	st := Config{OCR: m.OCR}.StrategyFor("")
	return m.OCR.Strategy, st.Render
}

// resolvedStrategy is the full read-policy block NewWorker puts on the
// Worker: the host's per-index resolution when it made one, else the
// project default resolved from OCRConfig alone — the same fallback
// resolvedOCRStrategy keeps for the Render policy.
func (m Models) resolvedStrategy() StrategyConfig {
	if m.StrategyResolved {
		return m.Strategy
	}
	return Config{OCR: m.OCR}.StrategyFor("")
}

// attachStrategyCheapOCR is AttachCheapOCR under a resolved strategy: it
// records the strategy name on the OCR (so the record step can name it)
// and attaches with the strategy's Render policy.
func attachStrategyCheapOCR(ocr *OCR, oc OCRConfig, strategy string, render RenderPolicy) {
	if ocr == nil {
		return
	}
	ocr.Strategy = strategy
	if err := AttachCheapOCR(ocr, oc, render); err != nil {
		fmt.Fprintf(os.Stderr, "raglit: %v — OCR falling back to vision-only\n", err)
	}
}

// TesseractOnlyOCR is an OCR with no vision model: the configured cheap engine,
// else tesseract when it is on PATH. nil when neither exists. Every page is
// taken from the engine as read (OCR.PageAsSeen), and figures are not
// described, since describing one needs the vision model.
func TesseractOnlyOCR(oc OCRConfig, strategy string, render RenderPolicy) *OCR {
	ocr := NewOCR(nil)
	attachStrategyCheapOCR(ocr, oc, strategy, render)
	if ocr.Cheap == nil {
		t := NewTesseractEngine(oc.TesseractBin, oc.TesseractLang)
		if _, err := exec.LookPath(t.Bin); err != nil {
			return nil
		}
		ocr.Cheap = t
	}
	ocr.DescribeFigures, ocr.Assist = false, false
	return ocr
}

// NewWorker wires a Worker with OCR (PDF) + LLM segmentation (text/code) when a
// vision model is configured; text-window sizing is resolved lazily on the first
// text job (probing + caching the model's context). No model → offline
// blank-line text + PDF-fails-gracefully.
//
// It also sets the store's identifier. pool, when non-nil, enables the
// cross-index pool (daemon only). m.Channels must be set (Models.Channels).
// setEmbedderFromModels sets store's ingest embedder from the resolved model
// in m: m.Embed.Model is the per-index choice (Config.EmbedModelFor, falling
// back to the project default when the index sets none), and the store's
// embedder is what ingest embeds with. A nil store or an empty model leaves
// the store as-is (the registry's project-default embedder, when one is set).
// Factored from NewWorker so the resolution can be asserted without the
// endpoint probe NewWorker performs.
func setEmbedderFromModels(store *Store, m Models) {
	if store == nil || m.Embed.Model == "" {
		return
	}
	store.SetEmbedder(m.Embedder())
}

func NewWorker(store *Store, m Models, pool *Pool) *Worker {
	m.Channels = m.channels()
	w := &Worker{Store: store, Code: m.Code}
	// Machine-set seen-in rulings go to the trail beside the documents.
	// When the store's home is a project's .raglit/ directory, that trail
	// is its parent; a daemon home serving other projects leaves
	// Judgements nil and extractAttachments resolves the document's own
	// project instead. Best-effort: opening failing must not block ingest.
	if store != nil && store.withHome && filepath.Base(string(store.home)) == ProjectHomeName {
		if js, err := OpenJudgements(AuditPath(filepath.Dir(string(store.home)))); err == nil {
			w.Judgements = js
		}
	}
	// The strategy this worker's index resolves to, once: both OCR paths
	// attach with it, and the pool recipe keys on its name.
	strategyName, strategyRender := m.resolvedOCRStrategy()
	// The full block, carried the same way: the page-read consults
	// Worker.Strategy, so it must be the per-index resolution, not
	// whatever the project default happened to be. The OCR carries the
	// same block (ReadStrategy) because the page-read decision point
	// reaches it through OCR alone.
	fullStrategy := m.resolvedStrategy()
	w.Strategy = fullStrategy
	// This worker's per-job token tally (tokentally.go). Set BEFORE the embed
	// probe and every usageHook/UsageVector below, because those wrap clients
	// that capture m.OnUsage into a closure at build time: a listener installed
	// later would be invisible to a client already wrapped. Chaining, not
	// replacing, keeps whatever a host put on OnUsage (a budget, a log) working.
	// Safe to close over: like w.Retries it is emptied and taken at the job
	// boundary, and the worker drains one job at a time.
	w.Tokens = &TokenTally{}
	prevUsage := m.OnUsage
	m.OnUsage = func(role, model string, u llm.Usage, estimated bool) {
		w.Tokens.Observe(role, model, u, estimated)
		if prevUsage != nil {
			prevUsage(role, model, u, estimated)
		}
	}
	// Audio ingest turns on with the MODEL alone.
	if m.Audio.Model != "" {
		// Gated on the same channels as every other model. The daemon starts one
		// runner per lane slot and will offer several recordings at once; oidio
		// holds a single recogniser behind corrallm, and the width for it is
		// learned from its own 429s rather than assumed here.
		w.STT = &STT{BaseURL: m.Audio.BaseURL, APIKey: m.Audio.APIKey, Model: m.Audio.Model, Chan: m.Channels}
	}
	// Deterministic text fragmenter params (config-or-default), with the fragment
	// ceiling capped by the embed model's probed input limit.
	// The embed model's input limit is DISCOVERED, not configured: it is a fact
	// about the endpoint, and leaving it at zero means "no cap", which is how
	// fragments came to be sized by taste with nothing checking them.
	embedLimit := m.EmbedLimitChars
	embedLimitTokens, embedCounter := 0, TokenCounter(nil)
	if m.Embed.Model != "" {
		ec := m.client("embed", m.Embed)
		probeEmbedder := NewEmbedder(ec, m.Embed.Model)
		probeEmbedder.probeHost = probeHost(m.Embed.BaseURL)
		embedLimit = store.EmbedLimitChars(context.Background(),
			probeEmbedder, m.EmbedLimitChars)
		// The character number above is a conversion; this is the limit itself.
		// A fragment inside the character ceiling can still be past the token one
		// — 16128 characters of a scanned brief is 10240 tokens against an 8192
		// window — and that refusal fails the document at the embed stage.
		embedLimitTokens = store.EmbedLimitTokens(context.Background(), ec,
			m.Embed.Model, m.EmbedLimitTokens)
		if ec.HasTokenizer(context.Background()) {
			embedCounter = ec
		}
		if embedLimitTokens > 0 {
			log.Printf("raglit: embed limit model=%s %d tokens (exact counting: %v)",
				m.Embed.Model, embedLimitTokens, embedCounter != nil)
		}
		// Set the store's embedder from the probe client: one client, one
		// Configure call. The client is wrapped with the model's admission
		// channel and the OnUsage report, same as Models.Embedder.
		if store != nil {
			ec.OnRetry = m.Channels.Observe(m.Embed.Model, ec.OnRetry)
			store.SetEmbedder(NewEmbedder(
				m.UsageVector(m.Channels.GateVector(ec, m.Embed.Model)),
				m.Embed.Model))
		}
	}
	w.Frag = FragConfig{
		Window:            m.FragWindow,
		Stride:            m.FragStride,
		Floor:             m.FragFloor,
		CodeCeiling:       m.CodeCeiling,
		EmbedLimit:        embedLimit,
		EmbedLimitTokens:  embedLimitTokens,
		EmbedTokenCounter: embedCounter,
		FigurePrompt:      FigurePromptVersion(),
	}
	cheapEngine := m.OCR.CheapEngine
	if m.Vision.Model != "" {
		client := m.client("vision", m.Vision)
		m.usageHook(client, "vision", m.Vision.Model)
		// Every retry, recovery and give-up this client makes, attributed to the
		// job in flight. The client has always reported them; nothing was
		// listening, so a corpus took 244 upstream 5xx and 95 429s with no record
		// of any of it outside a sampled log.
		w.Retries = &RetryTally{}
		client.OnRetry = w.Retries.Observe
		// What the CHAT endpoint accepts as one request, discovered on the same
		// terms as the embed limit above and for the same reason: it is a fact
		// about the endpoint. Until this was probed, the fragments coming BACK
		// were capped by the embedder while the request carrying a page IN was
		// capped by nothing, and a page over the endpoint's physical batch failed
		// its whole document.
		w.Frag.SegmentInputLimit = store.ChatInputLimitTokens(
			context.Background(), hostProber{client, probeHost(m.Vision.BaseURL)}, m.Vision.Model, m.SegmentInputLimitTokens)
		// Counting is exact wherever the endpoint has a tokenizer. Without one,
		// sizes are estimated from a ratio learned per document — which is still
		// four times better than the constant it replaced, but is an estimate.
		if client.HasTokenizer(context.Background()) {
			w.Frag.TokenCounter = client
		}
		if w.Frag.SegmentInputLimit > 0 {
			log.Printf("raglit: chat input limit model=%s %d tokens (exact counting: %v)",
				m.Vision.Model, w.Frag.SegmentInputLimit, w.Frag.TokenCounter != nil)
		}
		// Printed once per index worker so the effective retry policy is visible
		// in the log. Without it, "5xx attempt 2/5" in a log is ambiguous between
		// "the cap was not raised" and "this is not the client you think it is".
		log.Printf("raglit: ocr client model=%s 5xx-attempts=%d", m.Vision.Model, client.Retry5xxAttempts)
		// Gated on the VISION model's own channel — and only it. This is the
		// change: transcription used to be serialised against segmentation and
		// embedding by one "the GPU admits one" slot in the scheduler, and those
		// are three different models on three different cards.
		w.OCR = NewOCR(gate(m.Channels, client, m.Vision.Model))
		// Recorded on every page this reads, so a transcription says which model
		// produced it (page_readings.model) rather than only "machine".
		w.OCR.Model = m.Vision.Model
		// What the corpus owner says about reading THIS collection, carried into
		// every prompt that reads it. Read once here rather than per page: it is
		// a property of the index, and the worker is per-index.
		w.OCR.Collection = store.IndexHint()
		w.OCR.ReadStrategy = fullStrategy
		attachStrategyCheapOCR(w.OCR, m.OCR, strategyName, strategyRender)
		// Only used when a page escalates to the VLM (llm-seg); text never does.
		// Its own client, because the segmenter's job is a structured tool call
		// over TEXT and the vision model is chosen for reading PIXELS.
		seg := m.segmentRole()
		segClient := m.client("segment", seg)
		m.usageHook(segClient, "segment", seg.Model)
		// The tally is chained here too. It was only ever on the vision client,
		// so a segmentation that fought the endpoint for two minutes contributed
		// nothing to the job's retry record — and the 429s that must narrow the
		// segment model's channel were not being seen at all.
		segClient.OnRetry = w.Retries.Observe
		w.Segmenter = NewSegmenter(gate(m.Channels, segClient, seg.Model))
		w.Segmenter.Collection = store.IndexHint()
		if m.Segment.Model != "" && m.Segment.Model != m.Vision.Model {
			log.Printf("raglit: segmenter model=%s (vision model=%s)", m.Segment.Model, m.Vision.Model)
		}
	} else if ocr := TesseractOnlyOCR(m.OCR, strategyName, strategyRender); ocr != nil {
		// No vision model (USER 2026-10-22: vision may be unavailable): scans and
		// images are read by the local engine alone. Without one, they fail as
		// unreadable, which is what w.OCR == nil already does.
		ocr.ReadStrategy = fullStrategy
		w.OCR = ocr
		cheapEngine = ocr.Cheap.Name()
		log.Printf("raglit: no vision model — scans and images are read by %s only", cheapEngine)
	}
	// What each ingested document IS, asked once per document (identity.go). Set
	// on the STORE rather than the worker because the identity call happens in
	// the commit path, which is the store's — and setting it here covers every
	// route into that path: each of the daemon's per-index workers.
	store.SetIdentifier(m.Identifier())
	// Cross-index pool (daemon only): key ingest work by (recipe, file). The
	// recipe is the models + config that shape the output — including the
	// fragmenter (§5) — so alt models OR a stride change reprocess.
	if pool != nil {
		w.Pool = pool
		fw, fs, ff := ResolveFragParams(m.FragWindow, m.FragStride, m.FragFloor, m.EmbedLimitChars)
		w.RecipeHash = HashHex([]byte(ingestRecipe(recipeInputs{
			VisionModel: m.Vision.Model, EmbedModel: m.Embed.Model,
			CheapEngine: cheapEngine,
			FragWindow:  fw, FragStride: fs, FragFloor: ff,
			IndexHint:   store.IndexHint(),
			OCRStrategy: strategyName,
		})))
	}
	return w
}

// recipeInputs is everything that shapes a document's INDEXED OUTPUT — the
// models, the fragmenter, and the corpus hint.
type recipeInputs struct {
	VisionModel string
	EmbedModel  string
	CheapEngine string
	FragWindow  int
	FragStride  int
	FragFloor   int
	// IndexHint is the corpus owner's account of how to read this collection.
	// It is IN the recipe because it changes the transcription and segmentation
	// prompts: a page read under one hint is not the same page read under
	// another. Left out, editing a hint would leave every already-pooled
	// document replaying the reading it got under the old one, and nothing
	// would say so — the pool would report a hit and the job would report done.
	IndexHint string
	// OCRStrategy is the resolved ocr strategy name for the index. It is IN
	// the recipe because it changes the Render policy pages are read under:
	// a page read under one strategy is not the same page read under
	// another, and re-strategizing an index must not replay a pooled
	// reading made under the old one.
	OCRStrategy string
}

// ingestRecipe renders the pool key's inputs. Its own function so the thing
// that must not silently lose a term can be asserted on.
func ingestRecipe(in recipeInputs) string {
	return fmt.Sprintf("seg=%s|emb=%s|ocr=%s|frag=overlap,w=%d,s=%d,f=%d|fig=%d|hint=%s|strat=%s",
		in.VisionModel, in.EmbedModel, in.CheapEngine,
		in.FragWindow, in.FragStride, in.FragFloor,
		FigurePromptVersion(), HashHex([]byte(in.IndexHint)), in.OCRStrategy)
}
