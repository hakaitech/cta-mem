package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"github.com/spf13/cobra"
)

var (
	searchSemantic  bool
	searchLexical   bool
	searchHybrid    bool
	searchSession   string
	searchType      string
	searchTag       string
	searchDepth     bool
	searchLimit     int
)

func init() {
	searchCmd.Flags().BoolVar(&searchSemantic, "semantic", false, "Use semantic (vector) search only")
	searchCmd.Flags().BoolVar(&searchLexical, "lexical", false, "Use lexical (full-text) search only")
	searchCmd.Flags().BoolVar(&searchHybrid, "hybrid", false, "Use hybrid search (RRF fusion)")
	searchCmd.Flags().StringVar(&searchSession, "session", "", "Filter by session ID")
	searchCmd.Flags().StringVar(&searchType, "type", "", "Filter by memory type")
	searchCmd.Flags().StringVar(&searchTag, "tag", "", "Filter by tag")
	searchCmd.Flags().BoolVar(&searchDepth, "depth", false, "Show full memory content in results")
	searchCmd.Flags().IntVar(&searchLimit, "limit", 20, "Max results to return")
	rootCmd.AddCommand(searchCmd)
}

var searchCmd = &cobra.Command{
	Use:   "search <query>",
	Short: "Search memories (full-text, semantic, or hybrid)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		query := args[0]
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		mode := resolveSearchMode(ctx, pool)

		switch mode {
		case "semantic":
			return runSemanticSearch(ctx, pool, query)
		case "hybrid":
			return runHybridSearch(ctx, pool, query)
		default:
			return runLexicalSearch(ctx, pool, query)
		}
	},
}

func resolveSearchMode(ctx context.Context, pool *pgxpool.Pool) string {
	if searchSemantic {
		return "semantic"
	}
	if searchLexical {
		return "lexical"
	}
	if searchHybrid {
		return "hybrid"
	}
	var embeddedCount int
	err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM memories WHERE embedding IS NOT NULL`).Scan(&embeddedCount)
	if err != nil || embeddedCount == 0 {
		return "lexical"
	}
	return "hybrid"
}

// buildFilterClause constructs WHERE conditions for --session, --type, --tag filters.
// Returns the clause string (starting with " AND ...") and the args to append.
// argOffset is the next $N placeholder number.
func buildFilterClause(argOffset int) (string, []any) {
	var clauses []string
	var args []any
	idx := argOffset

	if searchSession != "" {
		clauses = append(clauses, fmt.Sprintf("session_id = $%d", idx))
		args = append(args, searchSession)
		idx++
	}
	if searchType != "" {
		clauses = append(clauses, fmt.Sprintf("type = $%d", idx))
		args = append(args, searchType)
		idx++
	}
	if searchTag != "" {
		clauses = append(clauses, fmt.Sprintf("$%d = ANY(tags)", idx))
		args = append(args, searchTag)
		idx++
	}

	if len(clauses) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(clauses, " AND "), args
}

// searchResultFull holds a unified search result with optional content.
type searchResultFull struct {
	ID          int      `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	SessionID   *string  `json:"session_id,omitempty"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`
	Score       float64  `json:"score"`
	ScoreLabel  string   `json:"score_type"`
	Content     string   `json:"content,omitempty"`
}

func printResults(results []searchResultFull, mode string) error {
	if OutputJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"mode":    mode,
			"count":   len(results),
			"results": results,
		})
	}

	fmt.Printf("[%s search]\n", mode)

	if len(results) == 0 {
		fmt.Println("No results found.")
		return nil
	}

	scoreHeader := "RANK"
	if mode == "semantic" {
		scoreHeader = "SIMILARITY"
	} else if mode == "hybrid" {
		scoreHeader = "RRF"
	}

	fmt.Printf("%-6s %-30s %-12s %-10s %s\n", "ID", "NAME", "TYPE", scoreHeader, "DESCRIPTION")
	fmt.Println(repeatChar('-', 105))

	for _, r := range results {
		fmt.Printf("%-6d %-30s %-12s %-10.4f %s\n",
			r.ID, truncate(r.Name, 30), r.Type, r.Score, truncate(r.Description, 60))

		if searchDepth && r.Content != "" {
			fmt.Println("  --- content ---")
			lines := strings.Split(r.Content, "\n")
			for _, line := range lines {
				fmt.Printf("  | %s\n", line)
			}
			fmt.Println("  --- end ---")
		}
	}

	fmt.Printf("\n%d result(s)\n", len(results))
	return nil
}

// --- Lexical search ---

func runLexicalSearch(ctx context.Context, pool *pgxpool.Pool, query string) error {
	filterClause, filterArgs := buildFilterClause(2) // $1 is the query

	selectContent := ""
	if searchDepth {
		selectContent = ", content"
	}

	sql := fmt.Sprintf(`
		SELECT id, name, type, session_id,
		       ts_rank(tsv, plainto_tsquery($1)) AS rank,
		       LEFT(COALESCE(description, ''), 100) AS desc_snippet,
		       COALESCE(tags, '{}')%s
		FROM memories
		WHERE tsv @@ plainto_tsquery($1)%s
		ORDER BY rank DESC
		LIMIT %d
	`, selectContent, filterClause, searchLimit)

	allArgs := append([]any{query}, filterArgs...)

	rows, err := pool.Query(ctx, sql, allArgs...)
	if err != nil {
		return fmt.Errorf("search query failed: %w", err)
	}
	defer rows.Close()

	var results []searchResultFull
	for rows.Next() {
		var r searchResultFull
		r.ScoreLabel = "rank"
		scanDest := []any{&r.ID, &r.Name, &r.Type, &r.SessionID, &r.Score, &r.Description, &r.Tags}
		if searchDepth {
			scanDest = append(scanDest, &r.Content)
		}
		if err := rows.Scan(scanDest...); err != nil {
			return fmt.Errorf("scan failed: %w", err)
		}
		results = append(results, r)
	}

	return printResults(results, "lexical")
}

// --- Semantic search ---

func runSemanticSearch(ctx context.Context, pool *pgxpool.Pool, query string) error {
	warnEmbedModelSkew(ctx, pool)
	tuneVectorSearch(ctx, pool, searchLimit)
	queryVec, err := embedText(ctx, query)
	if err != nil {
		return fmt.Errorf("embed query: %w", err)
	}

	filterClause, filterArgs := buildFilterClause(2) // $1 is the vector

	selectContent := ""
	if searchDepth {
		selectContent = ", content"
	}

	sql := fmt.Sprintf(`
		SELECT id, name, type, session_id,
		       1 - (embedding <=> $1) AS similarity,
		       COALESCE(substring(description for 100), '') AS desc_snippet,
		       COALESCE(tags, '{}')%s
		FROM memories
		WHERE embedding IS NOT NULL%s
		ORDER BY embedding <=> $1
		LIMIT %d
	`, selectContent, filterClause, searchLimit)

	allArgs := append([]any{pgvector.NewVector(queryVec)}, filterArgs...)

	rows, err := pool.Query(ctx, sql, allArgs...)
	if err != nil {
		return fmt.Errorf("semantic search query failed: %w", err)
	}
	defer rows.Close()

	var results []searchResultFull
	for rows.Next() {
		var r searchResultFull
		r.ScoreLabel = "similarity"
		scanDest := []any{&r.ID, &r.Name, &r.Type, &r.SessionID, &r.Score, &r.Description, &r.Tags}
		if searchDepth {
			scanDest = append(scanDest, &r.Content)
		}
		if err := rows.Scan(scanDest...); err != nil {
			return fmt.Errorf("scan failed: %w", err)
		}
		results = append(results, r)
	}

	return printResults(results, "semantic")
}

// --- Hybrid search (RRF) ---

func runHybridSearch(ctx context.Context, pool *pgxpool.Pool, query string) error {
	const rrfK = 60

	lexicalResults, err := fetchLexicalResults(ctx, pool, query)
	if err != nil {
		return err
	}
	semanticResults, err := fetchSemanticResults(ctx, pool, query)
	if err != nil {
		return err
	}

	scores := make(map[int]*searchResultFull)

	for rank, r := range lexicalResults {
		if _, ok := scores[r.ID]; !ok {
			scores[r.ID] = &searchResultFull{
				ID: r.ID, Name: r.Name, Type: r.Type,
				SessionID: r.SessionID, Description: r.Description,
				Tags: r.Tags, Content: r.Content, ScoreLabel: "rrf",
			}
		}
		scores[r.ID].Score += 1.0 / float64(rrfK+rank+1)
	}

	for rank, r := range semanticResults {
		if _, ok := scores[r.ID]; !ok {
			scores[r.ID] = &searchResultFull{
				ID: r.ID, Name: r.Name, Type: r.Type,
				SessionID: r.SessionID, Description: r.Description,
				Tags: r.Tags, Content: r.Content, ScoreLabel: "rrf",
			}
		}
		scores[r.ID].Score += 1.0 / float64(rrfK+rank+1)
	}

	ranked := make([]*searchResultFull, 0, len(scores))
	for _, r := range scores {
		ranked = append(ranked, r)
	}
	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].Score > ranked[j].Score
	})

	if len(ranked) > searchLimit {
		ranked = ranked[:searchLimit]
	}

	// Convert to value slice for printResults
	results := make([]searchResultFull, len(ranked))
	for i, r := range ranked {
		results[i] = *r
	}

	return printResults(results, "hybrid")
}

func fetchLexicalResults(ctx context.Context, pool *pgxpool.Pool, query string) ([]searchResultFull, error) {
	filterClause, filterArgs := buildFilterClause(2)

	selectContent := ""
	if searchDepth {
		selectContent = ", content"
	}

	sql := fmt.Sprintf(`
		SELECT id, name, type, session_id,
		       LEFT(COALESCE(description, ''), 100) AS desc_snippet,
		       COALESCE(tags, '{}')%s
		FROM memories
		WHERE tsv @@ plainto_tsquery($1)%s
		ORDER BY ts_rank(tsv, plainto_tsquery($1)) DESC
		LIMIT %d
	`, selectContent, filterClause, searchLimit)

	allArgs := append([]any{query}, filterArgs...)

	rows, err := pool.Query(ctx, sql, allArgs...)
	if err != nil {
		return nil, fmt.Errorf("lexical query failed: %w", err)
	}
	defer rows.Close()

	var results []searchResultFull
	for rows.Next() {
		var r searchResultFull
		scanDest := []any{&r.ID, &r.Name, &r.Type, &r.SessionID, &r.Description, &r.Tags}
		if searchDepth {
			scanDest = append(scanDest, &r.Content)
		}
		if err := rows.Scan(scanDest...); err != nil {
			return nil, fmt.Errorf("scan lexical result: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

func fetchSemanticResults(ctx context.Context, pool *pgxpool.Pool, query string) ([]searchResultFull, error) {
	warnEmbedModelSkew(ctx, pool)
	tuneVectorSearch(ctx, pool, searchLimit)
	queryVec, err := embedText(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("embed query for hybrid: %w", err)
	}

	filterClause, filterArgs := buildFilterClause(2)

	selectContent := ""
	if searchDepth {
		selectContent = ", content"
	}

	sql := fmt.Sprintf(`
		SELECT id, name, type, session_id,
		       COALESCE(substring(description for 100), '') AS desc_snippet,
		       COALESCE(tags, '{}')%s
		FROM memories
		WHERE embedding IS NOT NULL%s
		ORDER BY embedding <=> $1
		LIMIT %d
	`, selectContent, filterClause, searchLimit)

	allArgs := append([]any{pgvector.NewVector(queryVec)}, filterArgs...)

	rows, err := pool.Query(ctx, sql, allArgs...)
	if err != nil {
		return nil, fmt.Errorf("semantic query failed: %w", err)
	}
	defer rows.Close()

	var results []searchResultFull
	for rows.Next() {
		var r searchResultFull
		scanDest := []any{&r.ID, &r.Name, &r.Type, &r.SessionID, &r.Description, &r.Tags}
		if searchDepth {
			scanDest = append(scanDest, &r.Content)
		}
		if err := rows.Scan(scanDest...); err != nil {
			return nil, fmt.Errorf("scan semantic result: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func repeatChar(c byte, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = c
	}
	return string(b)
}
