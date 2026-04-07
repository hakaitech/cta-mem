package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(statsCmd)
}

var statsCmd = &cobra.Command{
	Use:   "stats",
	Short: "Show memory statistics",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		var totalMemories, totalSessions, totalEmbedded int
		err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM memories`).Scan(&totalMemories)
		if err != nil {
			return fmt.Errorf("failed to count memories: %w", err)
		}
		err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&totalSessions)
		if err != nil {
			return fmt.Errorf("failed to count sessions: %w", err)
		}
		err = pool.QueryRow(ctx, `SELECT COUNT(*) FROM memories WHERE embedding IS NOT NULL`).Scan(&totalEmbedded)
		if err != nil {
			return fmt.Errorf("failed to count embedded: %w", err)
		}

		// Count by type
		type typeCount struct {
			Type  string `json:"type"`
			Count int    `json:"count"`
		}
		rows, err := pool.Query(ctx, `SELECT type, COUNT(*) FROM memories GROUP BY type ORDER BY count DESC`)
		if err != nil {
			return fmt.Errorf("type query failed: %w", err)
		}
		defer rows.Close()

		var typeCounts []typeCount
		for rows.Next() {
			var tc typeCount
			if err := rows.Scan(&tc.Type, &tc.Count); err != nil {
				return fmt.Errorf("scan failed: %w", err)
			}
			typeCounts = append(typeCounts, tc)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Session status counts
		type statusCount struct {
			Status string `json:"status"`
			Count  int    `json:"count"`
		}
		srows, err := pool.Query(ctx, `SELECT status, COUNT(*) FROM sessions GROUP BY status ORDER BY status`)
		if err != nil {
			return fmt.Errorf("session status query failed: %w", err)
		}
		defer srows.Close()

		var statusCounts []statusCount
		for srows.Next() {
			var sc statusCount
			if err := srows.Scan(&sc.Status, &sc.Count); err != nil {
				return fmt.Errorf("scan failed: %w", err)
			}
			statusCounts = append(statusCounts, sc)
		}

		// Date range
		var oldest, newest *time.Time
		if totalMemories > 0 {
			var o, n time.Time
			err = pool.QueryRow(ctx, `SELECT MIN(created_at), MAX(created_at) FROM memories`).Scan(&o, &n)
			if err != nil {
				return fmt.Errorf("date query failed: %w", err)
			}
			oldest = &o
			newest = &n
		}

		if OutputJSON {
			result := map[string]any{
				"total_memories":    totalMemories,
				"total_sessions":    totalSessions,
				"total_embedded":    totalEmbedded,
				"pending_embedding": totalMemories - totalEmbedded,
				"types":             typeCounts,
				"session_statuses":  statusCounts,
			}
			if oldest != nil {
				result["oldest_memory"] = oldest.Format(time.RFC3339)
				result["newest_memory"] = newest.Format(time.RFC3339)
			}
			return json.NewEncoder(os.Stdout).Encode(result)
		}

		fmt.Printf("Total memories:  %d\n", totalMemories)
		fmt.Printf("Total sessions:  %d\n", totalSessions)
		fmt.Printf("Embedded:        %d / %d\n", totalEmbedded, totalMemories)

		fmt.Println("\nMemories by type:")
		for _, tc := range typeCounts {
			fmt.Printf("  %-12s %d\n", tc.Type, tc.Count)
		}

		fmt.Println("\nSessions by status:")
		for _, sc := range statusCounts {
			fmt.Printf("  %-12s %d\n", sc.Status, sc.Count)
		}

		if oldest != nil {
			fmt.Printf("\nOldest memory:   %s\n", oldest.Format(time.RFC3339))
			fmt.Printf("Newest memory:   %s\n", newest.Format(time.RFC3339))
		}

		return nil
	},
}
