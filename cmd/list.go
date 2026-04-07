package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
)

var (
	listType    string
	listTag     string
	listSession string
)

func init() {
	listCmd.Flags().StringVar(&listType, "type", "", "Filter by memory type")
	listCmd.Flags().StringVar(&listTag, "tag", "", "Filter by tag")
	listCmd.Flags().StringVar(&listSession, "session", "", "Filter by session ID")
	rootCmd.AddCommand(listCmd)
}

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List all memories",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		sql := `
			SELECT id, name, type, session_id, created_at,
			       LEFT(COALESCE(description, ''), 80) AS desc_snippet,
			       COALESCE(tags, '{}') AS tags
			FROM memories
			WHERE 1=1
		`
		queryArgs := []any{}
		argIdx := 1

		if listType != "" {
			sql += fmt.Sprintf(" AND type = $%d", argIdx)
			queryArgs = append(queryArgs, listType)
			argIdx++
		}
		if listTag != "" {
			sql += fmt.Sprintf(" AND $%d = ANY(tags)", argIdx)
			queryArgs = append(queryArgs, listTag)
			argIdx++
		}
		if listSession != "" {
			sql += fmt.Sprintf(" AND session_id = $%d", argIdx)
			queryArgs = append(queryArgs, listSession)
			argIdx++
		}

		sql += " ORDER BY created_at DESC"

		rows, err := pool.Query(ctx, sql, queryArgs...)
		if err != nil {
			return fmt.Errorf("list query failed: %w", err)
		}
		defer rows.Close()

		type memRow struct {
			ID          int      `json:"id"`
			Name        string   `json:"name"`
			Type        string   `json:"type"`
			SessionID   *string  `json:"session_id,omitempty"`
			Date        string   `json:"date"`
			Description string   `json:"description"`
			Tags        []string `json:"tags,omitempty"`
		}

		var memories []memRow
		for rows.Next() {
			var m memRow
			var createdAt time.Time
			if err := rows.Scan(&m.ID, &m.Name, &m.Type, &m.SessionID, &createdAt, &m.Description, &m.Tags); err != nil {
				return fmt.Errorf("scan failed: %w", err)
			}
			m.Date = createdAt.Format("2006-01-02")
			memories = append(memories, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(memories)
		}

		fmt.Printf("%-6s %-30s %-12s %-12s %s\n", "ID", "NAME", "TYPE", "DATE", "DESCRIPTION")
		fmt.Println(repeatChar('-', 100))
		for _, m := range memories {
			fmt.Printf("%-6d %-30s %-12s %-12s %s\n",
				m.ID, truncate(m.Name, 30), m.Type, m.Date, m.Description)
		}
		if len(memories) == 0 {
			fmt.Println("No memories found.")
		} else {
			fmt.Printf("\n%d memory(ies)\n", len(memories))
		}
		return nil
	},
}
