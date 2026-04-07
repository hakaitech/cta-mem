package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
)

func ollamaURL() string {
	if u := os.Getenv("CTA_OLLAMA_URL"); u != "" {
		return u
	}
	return "http://localhost:11434"
}

func embedModel() string {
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

func embedText(ctx context.Context, text string) ([]float32, error) {
	reqBody := ollamaEmbedRequest{
		Model: embedModel(),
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
		`UPDATE memories SET embedding = $1 WHERE id = $2`,
		pgvector.NewVector(vec), memoryID,
	)
	if err != nil {
		return fmt.Errorf("store embedding for memory #%d: %w", memoryID, err)
	}

	elapsed := time.Since(start).Milliseconds()
	fmt.Printf("Embedded memory #%d: %s (%dms)\n", memoryID, name, elapsed)
	return nil
}

// buildEmbedInput constructs weighted embedding input.
//
// Strategy: name and description are the primary search surfaces, so they
// are repeated to give them higher weight in the embedding space. The type
// is included as a categorical signal. Content is included once in full.
//
// Layout:
//
//	[NAME] [NAME] [TYPE: <type>] [DESCRIPTION] [DESCRIPTION] [CONTENT]
//
// This gives ~2x weight to name/description vs content body, which matches
// how users search (by topic/title, not by content verbatim).
func buildEmbedInput(name, memType, description, content string) string {
	var parts []string

	// Name repeated 2x for emphasis
	if name != "" {
		parts = append(parts, name)
		parts = append(parts, name)
	}

	// Type as categorical label
	if memType != "" {
		parts = append(parts, fmt.Sprintf("type: %s", memType))
	}

	// Description repeated 2x for emphasis
	if description != "" {
		parts = append(parts, description)
		parts = append(parts, description)
	}

	// Content body (once, full)
	if content != "" {
		// Trim to ~4000 chars to avoid exceeding model context
		// nomic-embed-text has an 8192 token context window
		if len(content) > 4000 {
			content = content[:4000]
		}
		parts = append(parts, content)
	}

	return strings.Join(parts, "\n")
}
