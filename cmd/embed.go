package cmd

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

var (
	embedAll     bool
	embedPending bool
)

func init() {
	embedCmd.Flags().BoolVar(&embedAll, "all", false, "Embed all memories missing embeddings")
	embedCmd.Flags().BoolVar(&embedPending, "pending", false, "Embed all memories missing embeddings (alias for --all)")
	rootCmd.AddCommand(embedCmd)
}

var embedCmd = &cobra.Command{
	Use:   "embed [id]",
	Short: "Generate embeddings for memories via Ollama",
	Long: `Embed memories using the Ollama embedding API.

  cta-mem embed <id>        Embed a single memory by ID
  cta-mem embed --all       Embed all memories missing embeddings
  cta-mem embed --pending   Same as --all`,
	Args: cobra.MaximumNArgs(1),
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

		// Single memory by ID
		if len(args) == 1 {
			id, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid id: %w", err)
			}
			return embedMemory(ctx, pool, id)
		}

		// Batch: all pending
		return embedAllPending(ctx, pool)
	},
}

// embedAllPending embeds every memory that has a NULL embedding.
func embedAllPending(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx,
		`SELECT id FROM memories WHERE embedding IS NULL ORDER BY id`,
	)
	if err != nil {
		return fmt.Errorf("query pending embeddings: %w", err)
	}
	defer rows.Close()

	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scan pending id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate pending rows: %w", err)
	}

	if len(ids) == 0 {
		fmt.Println("All memories already have embeddings.")
		return nil
	}

	fmt.Printf("Found %d memories without embeddings.\n", len(ids))

	embedded := 0
	errors := 0
	for _, id := range ids {
		if err := embedMemory(ctx, pool, id); err != nil {
			fmt.Printf("Error embedding memory #%d: %v\n", id, err)
			errors++
		} else {
			embedded++
		}
	}

	fmt.Printf("\nEmbedding complete: %d embedded, %d errors\n", embedded, errors)
	return nil
}
