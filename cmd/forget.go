package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

var (
	forgetFilePath  string
	forgetSessionID string
	forgetForce     bool
)

func init() {
	forgetCmd.Flags().StringVar(&forgetFilePath, "file", "", "Delete memory by file path")
	forgetCmd.Flags().StringVar(&forgetSessionID, "session", "", "Delete all memories in a session")
	forgetCmd.Flags().BoolVar(&forgetForce, "force", false, "Skip confirmation for bulk deletes")
	rootCmd.AddCommand(forgetCmd)
}

var forgetCmd = &cobra.Command{
	Use:   "forget [id]",
	Short: "Delete memories from the database",
	Long: `Delete memories by ID, file path, or session.

  cta-mem forget <id>                    Delete a single memory by ID
  cta-mem forget --file <path>           Delete memory by file path
  cta-mem forget --session <id>          Delete all memories in a session (requires --force)
  cta-mem forget --session <id> --force  Skip confirmation`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		if forgetSessionID != "" {
			return forgetBySession(ctx, pool)
		}
		if forgetFilePath != "" {
			return forgetByFile(ctx, pool)
		}
		if len(args) == 0 {
			return fmt.Errorf("provide a memory ID, --file <path>, or --session <id>")
		}

		id, err := strconv.Atoi(args[0])
		if err != nil {
			return fmt.Errorf("invalid id: %w", err)
		}
		return forgetByID(ctx, pool, id)
	},
}

func forgetByID(ctx context.Context, pool *pgxpool.Pool, id int) error {
	var name, memType string
	err := pool.QueryRow(ctx, `SELECT COALESCE(name,''), COALESCE(type,'') FROM memories WHERE id = $1`, id).Scan(&name, &memType)
	if err != nil {
		return fmt.Errorf("memory #%d not found: %w", id, err)
	}

	_, err = pool.Exec(ctx, `DELETE FROM memories WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete failed: %w", err)
	}

	if OutputJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"deleted": true, "id": id, "name": name, "type": memType,
		})
	}
	fmt.Printf("Deleted memory #%d: %s (%s)\n", id, name, memType)
	return nil
}

func forgetByFile(ctx context.Context, pool *pgxpool.Pool) error {
	var id int
	var name string
	err := pool.QueryRow(ctx, `SELECT id, COALESCE(name,'') FROM memories WHERE file_path = $1`, forgetFilePath).Scan(&id, &name)
	if err != nil {
		return fmt.Errorf("no memory found for file path: %s", forgetFilePath)
	}

	_, err = pool.Exec(ctx, `DELETE FROM memories WHERE file_path = $1`, forgetFilePath)
	if err != nil {
		return fmt.Errorf("delete failed: %w", err)
	}

	if OutputJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"deleted": true, "id": id, "name": name, "file_path": forgetFilePath,
		})
	}
	fmt.Printf("Deleted memory #%d: %s (file: %s)\n", id, name, forgetFilePath)
	return nil
}

func forgetBySession(ctx context.Context, pool *pgxpool.Pool) error {
	var count int
	err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM memories WHERE session_id = $1`, forgetSessionID).Scan(&count)
	if err != nil {
		return fmt.Errorf("count failed: %w", err)
	}
	if count == 0 {
		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"deleted": false, "session_id": forgetSessionID, "count": 0,
			})
		}
		fmt.Printf("No memories found in session %s\n", forgetSessionID)
		return nil
	}
	if !forgetForce {
		return fmt.Errorf("this will delete %d memories in session %s — use --force to confirm", count, forgetSessionID)
	}

	ct, err := pool.Exec(ctx, `DELETE FROM memories WHERE session_id = $1`, forgetSessionID)
	if err != nil {
		return fmt.Errorf("delete failed: %w", err)
	}

	if OutputJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"deleted": true, "session_id": forgetSessionID, "count": ct.RowsAffected(),
		})
	}
	fmt.Printf("Deleted %d memories from session %s\n", ct.RowsAffected(), forgetSessionID)
	return nil
}
