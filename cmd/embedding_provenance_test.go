package cmd

import (
	"errors"
	"os"
	"testing"
)

// A rejected key must be distinguishable from a transient failure: the first
// needs operator action, the second clears on retry. Conflating them is what
// let a dead key look like a quota blip.
func TestIsGeminiAuthError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"api key invalid detail", errors.New(`gemini returned status 400: {"error":{"status":"INVALID_ARGUMENT","details":[{"reason":"API_KEY_INVALID"}]}}`), true},
		{"api key invalid message", errors.New("API key not valid. Please pass a valid API key."), true},
		{"unauthenticated", errors.New("gemini returned status 401: UNAUTHENTICATED"), true},
		{"forbidden", errors.New("gemini returned status 403: PERMISSION_DENIED"), true},
		{"quota exhausted is transient", errors.New(`gemini returned status 429: {"error":{"status":"RESOURCE_EXHAUSTED"}}`), false},
		{"server error is transient", errors.New("gemini returned status 503: UNAVAILABLE"), false},
		{"network failure is transient", errors.New("dial tcp: i/o timeout"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isGeminiAuthError(c.err); got != c.want {
				t.Fatalf("isGeminiAuthError(%q) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// activeEmbedModel is what lands in embed_model, so it must track the provider
// exactly — a wrong label is worse than none, it makes the guard trust a lie.
func TestActiveEmbedModelTracksProvider(t *testing.T) {
	t.Setenv("CTA_EMBED_PROVIDER", "gemini")
	if got := activeEmbedModel(); got != geminiEmbedModel {
		t.Fatalf("gemini provider: got %q, want %q", got, geminiEmbedModel)
	}

	t.Setenv("CTA_EMBED_PROVIDER", "ollama")
	t.Setenv("CTA_EMBED_MODEL", "")
	if got := activeEmbedModel(); got != "nomic-embed-text" {
		t.Fatalf("ollama default: got %q, want nomic-embed-text", got)
	}

	t.Setenv("CTA_EMBED_MODEL", "mxbai-embed-large")
	if got := activeEmbedModel(); got != "mxbai-embed-large" {
		t.Fatalf("ollama override: got %q, want mxbai-embed-large", got)
	}
}

// An explicit provider must win over key presence; sniffing the key is what
// made a revoked credential select a backend that could not work.
func TestEmbedProviderExplicitOverridesKeyPresence(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "irrelevant-when-explicit")
	t.Setenv("CTA_EMBED_PROVIDER", "ollama")
	if got := embedProvider(); got != "ollama" {
		t.Fatalf("explicit override: got %q, want ollama", got)
	}

	os.Unsetenv("CTA_EMBED_PROVIDER")
	t.Setenv("GEMINI_API_KEY", "")
	if got := embedProvider(); got != "ollama" {
		t.Fatalf("no key: got %q, want ollama", got)
	}
}

// The tagged layout is the embedding input; drifting it silently re-embeds the
// whole corpus into a different place in the same vector space.
func TestBuildEmbedInputLayout(t *testing.T) {
	got := buildEmbedInput("n", "reference", "d", "c")
	want := "<step name=\"identity\">\n<turn role=\"name\">n</turn>\n<turn role=\"type\">reference</turn>\n</step>\n" +
		"<step name=\"description\">\n<turn role=\"trigger\">d</turn>\n</step>\n" +
		"<step name=\"content\">\n<turn role=\"knowledge\">c</turn>\n</step>\n"
	if got != want {
		t.Fatalf("layout drift:\n got: %q\nwant: %q", got, want)
	}
	if buildEmbedInput("", "", "", "") != "" {
		t.Fatal("empty input should produce empty string")
	}
	long := buildEmbedInput("n", "t", "d", string(make([]byte, 5000)))
	if len(long) > 4300 {
		t.Fatalf("content not truncated to ~4000: got %d bytes", len(long))
	}
}

// ef_search below the requested limit makes pgvector return fewer rows than
// asked for, so the floor matters as much as the default.
func TestHNSWEFSearch(t *testing.T) {
	t.Setenv("CTA_HNSW_EF_SEARCH", "")
	if got := hnswEFSearch(20); got != 200 {
		t.Fatalf("default: got %d, want 200", got)
	}
	if got := hnswEFSearch(500); got != 500 {
		t.Fatalf("limit above default must raise ef: got %d, want 500", got)
	}
	t.Setenv("CTA_HNSW_EF_SEARCH", "64")
	if got := hnswEFSearch(10); got != 64 {
		t.Fatalf("env override: got %d, want 64", got)
	}
	for _, bad := range []string{"0", "-5", "abc"} {
		t.Setenv("CTA_HNSW_EF_SEARCH", bad)
		if got := hnswEFSearch(10); got != 200 {
			t.Fatalf("invalid %q must fall back to default: got %d", bad, got)
		}
	}
}
