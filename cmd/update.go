package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

var (
	updateName        string
	updateDescription string
	updateType        string
	updateTags        string
	updateSession     string
	updateReembed     bool
)

func init() {
	updateCmd.Flags().StringVar(&updateName, "name", "", "New name")
	updateCmd.Flags().StringVar(&updateDescription, "description", "", "New description")
	updateCmd.Flags().StringVar(&updateType, "type", "", "New type (user|feedback|project|reference|context|analysis)")
	updateCmd.Flags().StringVar(&updateTags, "tags", "", "New tags (comma-separated)")
	updateCmd.Flags().StringVar(&updateSession, "session", "", "New session ID")
	updateCmd.Flags().BoolVar(&updateReembed, "reembed", false, "Force re-embedding after update")
	rootCmd.AddCommand(updateCmd)
}

var updateCmd = &cobra.Command{
	Use:   "update <id>",
	Short: "Update memory fields by ID",
	Long: `Update specific fields of a memory without re-indexing the whole file.

  cta-mem update 42 --name "New name" --description "New desc"
  cta-mem update 42 --type feedback --tags "a,b,c"
  cta-mem update 42 --session ctx-20260329-001 --reembed`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := strconv.Atoi(args[0])
		if err != nil {
			return fmt.Errorf("invalid id: %w", err)
		}

		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		return updateMemory(ctx, pool, id)
	},
}

func updateMemory(ctx context.Context, pool *pgxpool.Pool, id int) error {
	// Verify memory exists
	var currentName string
	err := pool.QueryRow(ctx, `SELECT COALESCE(name,'') FROM memories WHERE id = $1`, id).Scan(&currentName)
	if err != nil {
		return fmt.Errorf("memory #%d not found: %w", id, err)
	}

	// Build dynamic SET clauses
	setClauses := []string{}
	queryArgs := []any{}
	argIdx := 1

	needsReembed := updateReembed

	if updateName != "" {
		setClauses = append(setClauses, fmt.Sprintf("name = $%d", argIdx))
		queryArgs = append(queryArgs, updateName)
		argIdx++
		needsReembed = true
	}
	if updateDescription != "" {
		setClauses = append(setClauses, fmt.Sprintf("description = $%d", argIdx))
		queryArgs = append(queryArgs, updateDescription)
		argIdx++
		needsReembed = true
	}
	if updateType != "" {
		validTypes := map[string]bool{
			"user": true, "feedback": true, "project": true,
			"reference": true, "context": true, "analysis": true,
		}
		if !validTypes[updateType] {
			return fmt.Errorf("invalid type %q; must be one of: user, feedback, project, reference, context, analysis", updateType)
		}
		setClauses = append(setClauses, fmt.Sprintf("type = $%d", argIdx))
		queryArgs = append(queryArgs, updateType)
		argIdx++
	}
	if updateTags != "" {
		tags := []string{}
		for _, t := range strings.Split(updateTags, ",") {
			t = strings.TrimSpace(t)
			if t != "" {
				tags = append(tags, t)
			}
		}
		setClauses = append(setClauses, fmt.Sprintf("tags = $%d", argIdx))
		queryArgs = append(queryArgs, tags)
		argIdx++
	}
	if updateSession != "" {
		setClauses = append(setClauses, fmt.Sprintf("session_id = $%d", argIdx))
		queryArgs = append(queryArgs, updateSession)
		argIdx++
	}

	if len(setClauses) == 0 {
		return fmt.Errorf("no fields to update — use --name, --description, --type, --tags, or --session")
	}

	// Always update updated_at
	setClauses = append(setClauses, "updated_at = now()")

	query := fmt.Sprintf("UPDATE memories SET %s WHERE id = $%d",
		strings.Join(setClauses, ", "), argIdx)
	queryArgs = append(queryArgs, id)

	ct, err := pool.Exec(ctx, query, queryArgs...)
	if err != nil {
		return fmt.Errorf("update failed: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return fmt.Errorf("memory #%d not found", id)
	}

	// Re-embed if content-affecting fields changed
	if needsReembed && isOllamaAvailable() {
		if err := embedMemory(ctx, pool, id); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: re-embedding failed: %v\n", err)
		}
	}

	if OutputJSON {
		result := map[string]any{"updated": true, "id": id}
		if updateName != "" {
			result["name"] = updateName
		}
		if updateDescription != "" {
			result["description"] = updateDescription
		}
		if updateType != "" {
			result["type"] = updateType
		}
		if needsReembed {
			result["reembedded"] = true
		}
		return json.NewEncoder(os.Stdout).Encode(result)
	}

	displayName := currentName
	if updateName != "" {
		displayName = updateName
	}
	fmt.Printf("Updated memory #%d: %s\n", id, displayName)
	if needsReembed {
		fmt.Println("  -> re-embedded")
	}
	return nil
}
