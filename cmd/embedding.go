package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

// ---------------------------------------------------------------------------
// Provider resolution
// ---------------------------------------------------------------------------

// embedProvider returns "gemini" or "ollama" based on env/flags.
// Priority: CTA_EMBED_PROVIDER env > auto-detect (gemini if key exists, else ollama).
func embedProvider() string {
	if p := os.Getenv("CTA_EMBED_PROVIDER"); p != "" {
		return p
	}
	if os.Getenv("GEMINI_API_KEY") != "" {
		return "gemini"
	}
	return "ollama"
}

// ---------------------------------------------------------------------------
// Ollama backend
// ---------------------------------------------------------------------------

func ollamaURL() string {
	if u := os.Getenv("CTA_OLLAMA_URL"); u != "" {
		return u
	}
	return "http://localhost:11434"
}

func ollamaModel() string {
	if m := os.Getenv("CTA_EMBED_MODEL"); m != "" {
		return m
	}
	return "nomic-embed-text"
}

func isOllamaAvailable() bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Head(ollamaURL())
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

type ollamaEmbedRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
}

type ollamaEmbedResponse struct {
	Embeddings [][]float32 `json:"embeddings"`
}

func ollamaEmbedText(ctx context.Context, text string) ([]float32, error) {
	reqBody := ollamaEmbedRequest{
		Model: ollamaModel(),
		Input: text,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal embed request: %w", err)
	}

	url := ollamaURL() + "/api/embed"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create embed request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ollama embed call failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("ollama returned status %d: %s", resp.StatusCode, string(respBody))
	}

	var embedResp ollamaEmbedResponse
	if err := json.NewDecoder(resp.Body).Decode(&embedResp); err != nil {
		return nil, fmt.Errorf("decode embed response: %w", err)
	}

	if len(embedResp.Embeddings) == 0 || len(embedResp.Embeddings[0]) == 0 {
		return nil, fmt.Errorf("ollama returned empty embeddings")
	}

	return embedResp.Embeddings[0], nil
}

// ---------------------------------------------------------------------------
// Gemini backend
// ---------------------------------------------------------------------------

const (
	geminiEmbedModel = "gemini-embedding-001"
	geminiEmbedDims  = 768 // match existing pgvector column
	geminiBatchMax   = 100 // max texts per batchEmbedContents call
)

// activeEmbedModel names the model behind the current provider. Stored per row
// so a vector's origin is recoverable; two providers at the same dimensionality
// are otherwise indistinguishable and their similarity scores are meaningless.
func activeEmbedModel() string {
	if embedProvider() == "gemini" {
		return geminiEmbedModel
	}
	return ollamaModel()
}

// ensureEmbedSchema adds the provenance column. The schema is managed out of
// band, so this is idempotent and safe to call on every embed path.
func ensureEmbedSchema(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx,
		`ALTER TABLE memories ADD COLUMN IF NOT EXISTS embed_model text`)
	if err != nil {
		return fmt.Errorf("ensure embed_model column: %w", err)
	}
	return nil
}

// corpusEmbedModel returns the model behind most existing vectors, and how many
// rows disagree with it. Rows predating the column report as "" (unknown).
func corpusEmbedModel(ctx context.Context, pool *pgxpool.Pool) (string, int, error) {
	var model string
	var rows, others int
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(embed_model,''), count(*)
		FROM memories WHERE embedding IS NOT NULL
		GROUP BY 1 ORDER BY 2 DESC LIMIT 1`).Scan(&model, &rows)
	if err != nil {
		return "", 0, nil // empty corpus: nothing to disagree with
	}
	_ = pool.QueryRow(ctx, `
		SELECT count(*) FROM memories
		WHERE embedding IS NOT NULL AND COALESCE(embed_model,'') <> $1`,
		model).Scan(&others)
	return model, others, nil
}

// hnswEFSearch is the HNSW candidate-list size. pgvector defaults to 40, which
// under-recalls badly on this corpus: a dense cluster of near-duplicate session
// parts traps the greedy traversal, so isolated rows — including the true best
// match — are never reached. Raising it costs little at this scale.
func hnswEFSearch(limit int) int {
	ef := 200
	if v := os.Getenv("CTA_HNSW_EF_SEARCH"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ef = n
		}
	}
	if ef < limit {
		ef = limit // pgvector returns fewer than `limit` rows when ef_search < limit
	}
	return ef
}

// tuneVectorSearch raises recall for the connection about to run a vector scan.
func tuneVectorSearch(ctx context.Context, pool *pgxpool.Pool, limit int) {
	_, _ = pool.Exec(ctx, `SELECT set_config('hnsw.ef_search', $1, false)`,
		strconv.Itoa(hnswEFSearch(limit)))
}

// warnEmbedModelSkew tells the caller how much of the corpus the query vector
// cannot meaningfully rank. Those rows still surface lexically via hybrid, so
// this is a warning rather than an error.
func warnEmbedModelSkew(ctx context.Context, pool *pgxpool.Pool) {
	model, others, err := corpusEmbedModel(ctx, pool)
	if err != nil || others == 0 || model == "" {
		return
	}
	fmt.Fprintf(os.Stderr,
		"warning: %d row(s) were embedded by a model other than %q and will "+
			"score as noise against this query vector; "+
			"run: cta-mem embed --mismatched\n", others, model)
}

// guardEmbedModel refuses to write a vector from a different model than the one
// behind the corpus. Mixing spaces does not error at the database level: the
// dimensions match, so the damage shows up only as silently wrong rankings.
func guardEmbedModel(ctx context.Context, pool *pgxpool.Pool) error {
	if embedForce || embedMismatched {
		return nil
	}
	model, _, err := corpusEmbedModel(ctx, pool)
	if err != nil || model == "" || model == activeEmbedModel() {
		return nil
	}
	return fmt.Errorf(
		"refusing to write %s vectors into a corpus embedded by %s —\n"+
			"  their similarity scores are not comparable. Either set the provider\n"+
			"  back (CTA_EMBED_PROVIDER / GEMINI_API_KEY), or re-embed the whole\n"+
			"  corpus with: cta-mem embed --all --force",
		activeEmbedModel(), model)
}

func geminiAPIKey() string {
	return os.Getenv("GEMINI_API_KEY")
}

// --- Single embed ---

type geminiEmbedRequest struct {
	Model                string        `json:"model"`
	Content              geminiContent `json:"content"`
	OutputDimensionality int           `json:"outputDimensionality"`
}

type geminiContent struct {
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text string `json:"text"`
}

type geminiEmbedResponse struct {
	Embedding struct {
		Values []float32 `json:"values"`
	} `json:"embedding"`
}

func geminiEmbedText(ctx context.Context, text string) ([]float32, error) {
	key := geminiAPIKey()
	if key == "" {
		return nil, fmt.Errorf("GEMINI_API_KEY not set")
	}

	reqBody := geminiEmbedRequest{
		Model: "models/" + geminiEmbedModel,
		Content: geminiContent{
			Parts: []geminiPart{{Text: text}},
		},
		OutputDimensionality: geminiEmbedDims,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal gemini request: %w", err)
	}

	url := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:embedContent?key=%s",
		geminiEmbedModel, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create gemini request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini embed call failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("gemini returned status %d: %s", resp.StatusCode, string(respBody))
	}

	var embedResp geminiEmbedResponse
	if err := json.NewDecoder(resp.Body).Decode(&embedResp); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}

	if len(embedResp.Embedding.Values) == 0 {
		return nil, fmt.Errorf("gemini returned empty embedding")
	}

	return embedResp.Embedding.Values, nil
}

// --- Batch embed ---

type geminiBatchRequest struct {
	Requests []geminiBatchEntry `json:"requests"`
}

type geminiBatchEntry struct {
	Model                string        `json:"model"`
	Content              geminiContent `json:"content"`
	OutputDimensionality int           `json:"outputDimensionality"`
}

type geminiBatchResponse struct {
	Embeddings []struct {
		Values []float32 `json:"values"`
	} `json:"embeddings"`
}

// geminiBatchEmbed embeds up to 100 texts in a single API call.
// Returns one []float32 per input text, in order.
func geminiBatchEmbed(ctx context.Context, texts []string) ([][]float32, error) {
	key := geminiAPIKey()
	if key == "" {
		return nil, fmt.Errorf("GEMINI_API_KEY not set")
	}

	if len(texts) > geminiBatchMax {
		return nil, fmt.Errorf("batch size %d exceeds max %d", len(texts), geminiBatchMax)
	}

	entries := make([]geminiBatchEntry, len(texts))
	for i, t := range texts {
		entries[i] = geminiBatchEntry{
			Model: "models/" + geminiEmbedModel,
			Content: geminiContent{
				Parts: []geminiPart{{Text: t}},
			},
			OutputDimensionality: geminiEmbedDims,
		}
	}

	reqBody := geminiBatchRequest{Requests: entries}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal gemini batch: %w", err)
	}

	url := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:batchEmbedContents?key=%s",
		geminiEmbedModel, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create gemini batch request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini batch call failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("gemini batch returned status %d: %s", resp.StatusCode, string(respBody))
	}

	var batchResp geminiBatchResponse
	if err := json.NewDecoder(resp.Body).Decode(&batchResp); err != nil {
		return nil, fmt.Errorf("decode gemini batch response: %w", err)
	}

	if len(batchResp.Embeddings) != len(texts) {
		return nil, fmt.Errorf("gemini returned %d embeddings for %d inputs", len(batchResp.Embeddings), len(texts))
	}

	result := make([][]float32, len(texts))
	for i, e := range batchResp.Embeddings {
		if len(e.Values) == 0 {
			return nil, fmt.Errorf("gemini returned empty embedding at index %d", i)
		}
		result[i] = e.Values
	}

	return result, nil
}

// ---------------------------------------------------------------------------
// Unified interface
// ---------------------------------------------------------------------------

// embedText dispatches to the active provider.
//
// A rejected Gemini key is reported with a usable hint rather than a raw 400.
// Falling through to Ollama is opt-in (CTA_EMBED_FALLBACK=1) and never the
// default: it would write a second, incomparable vector space into the corpus.
func embedText(ctx context.Context, text string) ([]float32, error) {
	if embedProvider() != "gemini" {
		return ollamaEmbedText(ctx, text)
	}
	vec, err := geminiEmbedText(ctx, text)
	if err == nil || !isGeminiAuthError(err) {
		return vec, err
	}
	if os.Getenv("CTA_EMBED_FALLBACK") == "1" {
		fmt.Fprintf(os.Stderr,
			"warning: Gemini key rejected; CTA_EMBED_FALLBACK=1 so using %s — "+
				"this writes a vector space incomparable with existing rows\n",
			ollamaModel())
		return ollamaEmbedText(ctx, text)
	}
	return nil, fmt.Errorf("%w\n  GEMINI_API_KEY is set but rejected. Replace it, "+
		"or set CTA_EMBED_PROVIDER=ollama to use the local model", err)
}

// isGeminiAuthError reports whether a failure is the key being refused, as
// opposed to a transient problem like a quota ceiling that retrying can clear.
func isGeminiAuthError(err error) bool {
	s := err.Error()
	return strings.Contains(s, "API_KEY_INVALID") ||
		strings.Contains(s, "API key not valid") ||
		strings.Contains(s, "status 401") ||
		strings.Contains(s, "status 403")
}

// isEmbedAvailable returns true if the active provider is reachable.
func isEmbedAvailable() bool {
	switch embedProvider() {
	case "gemini":
		return geminiAPIKey() != ""
	default:
		return isOllamaAvailable()
	}
}

// ---------------------------------------------------------------------------
// Memory embedding (single)
// ---------------------------------------------------------------------------

func embedMemory(ctx context.Context, pool *pgxpool.Pool, memoryID int) error {
	var name, memType, description, content string
	err := pool.QueryRow(ctx,
		`SELECT COALESCE(name,''), COALESCE(type,''), COALESCE(description,''), COALESCE(content,'') FROM memories WHERE id = $1`,
		memoryID,
	).Scan(&name, &memType, &description, &content)
	if err != nil {
		return fmt.Errorf("fetch memory #%d: %w", memoryID, err)
	}

	text := buildEmbedInput(name, memType, description, content)
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("memory #%d has no textual content to embed", memoryID)
	}

	start := time.Now()
	vec, err := embedText(ctx, text)
	if err != nil {
		return fmt.Errorf("embed memory #%d: %w", memoryID, err)
	}

	_, err = pool.Exec(ctx,
		`UPDATE memories SET embedding = $1, embed_model = $2 WHERE id = $3`,
		pgvector.NewVector(vec), activeEmbedModel(), memoryID,
	)
	if err != nil {
		return fmt.Errorf("store embedding for memory #%d: %w", memoryID, err)
	}

	elapsed := time.Since(start).Milliseconds()
	fmt.Printf("Embedded memory #%d: %s (%dms) [%s]\n", memoryID, name, elapsed, embedProvider())
	return nil
}

// ---------------------------------------------------------------------------
// Batch embedding (Gemini only — falls back to sequential for Ollama)
// ---------------------------------------------------------------------------

// memoryRow holds the data needed to build embed input for a batch.
type memoryRow struct {
	ID          int
	Name        string
	Type        string
	Description string
	Content     string
}

// embedBatch embeds a slice of memories in one API call (Gemini) or sequentially (Ollama).
// Returns the count of successfully embedded memories.
func embedBatch(ctx context.Context, pool *pgxpool.Pool, rows []memoryRow) (int, int) {
	if embedProvider() != "gemini" || len(rows) == 0 {
		// Fallback: sequential
		ok, fail := 0, 0
		for _, r := range rows {
			if err := embedMemory(ctx, pool, r.ID); err != nil {
				fmt.Printf("Error embedding #%d: %v\n", r.ID, err)
				fail++
			} else {
				ok++
			}
		}
		return ok, fail
	}

	// Build texts
	texts := make([]string, len(rows))
	for i, r := range rows {
		texts[i] = buildEmbedInput(r.Name, r.Type, r.Description, r.Content)
	}

	start := time.Now()
	vecs, err := geminiBatchEmbed(ctx, texts)
	if err != nil {
		// Same provider, one row at a time — not a fallback. A provider-level
		// failure (bad key, quota) fails here too, just more slowly.
		fmt.Printf("Batch embed failed: %v — retrying sequentially (same provider)\n", err)
		ok, fail := 0, 0
		for _, r := range rows {
			if err := embedMemory(ctx, pool, r.ID); err != nil {
				fail++
			} else {
				ok++
			}
		}
		return ok, fail
	}
	apiElapsed := time.Since(start).Milliseconds()

	// Store all vectors
	ok, fail := 0, 0
	for i, r := range rows {
		_, err := pool.Exec(ctx,
			`UPDATE memories SET embedding = $1, embed_model = $2 WHERE id = $3`,
			pgvector.NewVector(vecs[i]), activeEmbedModel(), r.ID,
		)
		if err != nil {
			fmt.Printf("Error storing #%d: %v\n", r.ID, err)
			fail++
		} else {
			ok++
		}
	}

	fmt.Printf("Batch embedded %d memories (%dms API call) [gemini]\n", ok, apiElapsed)
	return ok, fail
}

// ---------------------------------------------------------------------------
// Tagged text construction
// ---------------------------------------------------------------------------

// buildEmbedInput constructs tagged embedding input using <step>/<turn> format.
//
// Strategy: instead of repeating fields for weight, we use explicit semantic
// tags that give the embedding model structural cues about what each piece
// of text represents. This matches the Dendrite tagged-text convention.
//
// Layout:
//
//	<step name="identity">
//	<turn role="name">{name}</turn>
//	<turn role="type">{type}</turn>
//	</step>
//	<step name="description">
//	<turn role="trigger">{description}</turn>
//	</step>
//	<step name="content">
//	<turn role="knowledge">{content}</turn>
//	</step>
//
// The "trigger" role on description signals "when would someone search for this?"
// while "knowledge" signals "what is the actual stored information?".
func buildEmbedInput(name, memType, description, content string) string {
	var b strings.Builder

	// Identity step: name + type
	if name != "" || memType != "" {
		b.WriteString("<step name=\"identity\">\n")
		if name != "" {
			b.WriteString(fmt.Sprintf("<turn role=\"name\">%s</turn>\n", name))
		}
		if memType != "" {
			b.WriteString(fmt.Sprintf("<turn role=\"type\">%s</turn>\n", memType))
		}
		b.WriteString("</step>\n")
	}

	// Description step: the search trigger
	if description != "" {
		b.WriteString("<step name=\"description\">\n")
		b.WriteString(fmt.Sprintf("<turn role=\"trigger\">%s</turn>\n", description))
		b.WriteString("</step>\n")
	}

	// Content step: the actual knowledge
	if content != "" {
		// Trim to ~4000 chars to stay within model context budget
		if len(content) > 4000 {
			content = content[:4000]
		}
		b.WriteString("<step name=\"content\">\n")
		b.WriteString(fmt.Sprintf("<turn role=\"knowledge\">%s</turn>\n", content))
		b.WriteString("</step>\n")
	}

	return b.String()
}

// buildSessionEmbedInput constructs tagged embedding input for ingested sessions.
// Sessions already contain <step>/<turn> tagged content from the ingest pipeline,
// so we wrap them with identity metadata and pass the content through.
func buildSessionEmbedInput(name, description, taggedContent string) string {
	var b strings.Builder

	b.WriteString("<step name=\"identity\">\n")
	b.WriteString(fmt.Sprintf("<turn role=\"name\">%s</turn>\n", name))
	b.WriteString("<turn role=\"type\">context</turn>\n")
	b.WriteString("</step>\n")

	if description != "" {
		b.WriteString("<step name=\"description\">\n")
		b.WriteString(fmt.Sprintf("<turn role=\"trigger\">%s</turn>\n", description))
		b.WriteString("</step>\n")
	}

	// Session content is already tagged — include directly, trimmed to budget
	if taggedContent != "" {
		if len(taggedContent) > 4000 {
			taggedContent = taggedContent[:4000]
		}
		b.WriteString(taggedContent)
	}

	return b.String()
}
