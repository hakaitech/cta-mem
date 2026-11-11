package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

var (
	embedAll        bool
	embedPending    bool
	embedForce      bool
	embedMismatched bool
)

func init() {
	embedCmd.Flags().BoolVar(&embedAll, "all", false, "Embed all memories missing embeddings")
	embedCmd.Flags().BoolVar(&embedPending, "pending", false, "Embed all memories missing embeddings (alias for --all)")
	embedCmd.Flags().BoolVar(&embedForce, "force", false, "Re-embed every memory, including rows that already have a vector")
	embedCmd.Flags().BoolVar(&embedMismatched, "mismatched", false, "Re-embed only rows not already embedded by the active model")
	rootCmd.AddCommand(embedCmd)
}

var embedCmd = &cobra.Command{
	Use:   "embed [id]",
	Short: "Generate embeddings for memories via Gemini or Ollama",
	Long: `Embed memories using the configured embedding provider.

Provider selection (in order):
  1. CTA_EMBED_PROVIDER env var ("gemini" or "ollama")
  2. Auto: gemini if GEMINI_API_KEY is set, else ollama

Each row records the model that produced its vector in embed_model. Vectors
from different models are not comparable even at equal dimensionality, so
writing into a corpus embedded by another model is refused unless --force.

Gemini uses batch embedding (up to 100 per API call) for --all.

  cta-mem embed <id>           Embed a single memory by ID
  cta-mem embed --all          Embed all memories missing embeddings
  cta-mem embed --pending      Same as --all
  cta-mem embed --mismatched   Re-embed rows from a different model
  cta-mem embed --all --force  Re-embed the entire corpus`,
	Args:         cobra.MaximumNArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 && !embedAll && !embedPending {
			return fmt.Errorf("provide a memory ID or use --all/--pending")
		}

		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		if err := ensureEmbedSchema(ctx, pool); err != nil {
			return err
		}
		if err := guardEmbedModel(ctx, pool); err != nil {
			return err
		}

		fmt.Printf("Provider: %s (%s)\n", embedProvider(), activeEmbedModel())
		if model, others, _ := corpusEmbedModel(ctx, pool); others > 0 {
			fmt.Printf("Note: %d row(s) disagree with the corpus model %q\n", others, model)
		}

		// Single memory
		if len(args) == 1 {
			var id int
			if _, err := fmt.Sscanf(args[0], "%d", &id); err != nil {
				return fmt.Errorf("invalid memory ID: %s", args[0])
			}
			return embedMemory(ctx, pool, id)
		}

		// Batch: all pending
		return embedAllPending(ctx, pool)
	},
}

// embedAllPending embeds every memory that has a NULL embedding.
// Uses batch API for Gemini, sequential for Ollama.
func embedAllPending(ctx context.Context, pool *pgxpool.Pool) error {
	where, args := "embedding IS NULL", []any{}
	switch {
	case embedForce:
		where = "TRUE"
	case embedMismatched:
		where = "embedding IS NULL OR COALESCE(embed_model,'') <> $1"
		args = append(args, activeEmbedModel())
	}

	rows, err := pool.Query(ctx,
		`SELECT id, COALESCE(name,''), COALESCE(type,''), COALESCE(description,''), COALESCE(content,'')
		 FROM memories WHERE `+where+` ORDER BY id`, args...,
	)
	if err != nil {
		return fmt.Errorf("query pending embeddings: %w", err)
	}
	defer rows.Close()

	var pending []memoryRow
	for rows.Next() {
		var r memoryRow
		if err := rows.Scan(&r.ID, &r.Name, &r.Type, &r.Description, &r.Content); err != nil {
			return fmt.Errorf("scan row: %w", err)
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate pending rows: %w", err)
	}

	if len(pending) == 0 {
		fmt.Println("Nothing to embed.")
		return nil
	}

	fmt.Printf("Found %d memories to embed.\n", len(pending))

	start := time.Now()
	totalOK, totalFail := 0, 0

	if embedProvider() == "gemini" {
		// Process in batches of geminiBatchMax (100)
		for i := 0; i < len(pending); i += geminiBatchMax {
			end := i + geminiBatchMax
			if end > len(pending) {
				end = len(pending)
			}
			batch := pending[i:end]
			fmt.Printf("Batch %d-%d of %d...\n", i+1, end, len(pending))
			ok, fail := embedBatch(ctx, pool, batch)
			totalOK += ok
			totalFail += fail
		}
	} else {
		// Sequential for Ollama
		for _, r := range pending {
			if err := embedMemory(ctx, pool, r.ID); err != nil {
				fmt.Printf("Error embedding memory #%d: %v\n", r.ID, err)
				totalFail++
			} else {
				totalOK++
			}
		}
	}

	elapsed := time.Since(start)
	fmt.Printf("\nDone: %d embedded, %d errors (%s)\n", totalOK, totalFail, elapsed.Round(time.Millisecond))
	return nil
}
