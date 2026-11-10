package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
)

// sessionsBaseDir is overridable via CTA_SESSIONS_DIR for hosts without /mnt (e.g. macOS).
var sessionsBaseDir = func() string {
	if v := os.Getenv("CTA_SESSIONS_DIR"); v != "" {
		return v
	}
	return "/mnt/hs_data/CTA/sessions"
}()

var (
	sessionAutoTopic string
	sessionAutoJSON  bool
)

func init() {
	rootCmd.AddCommand(sessionNewCmd)
	rootCmd.AddCommand(sessionListCmd)
	rootCmd.AddCommand(sessionCloseCmd)
	rootCmd.AddCommand(sessionStatusCmd)
	rootCmd.AddCommand(sessionSummaryCmd)

	sessionAutoCmd.Flags().StringVar(&sessionAutoTopic, "topic", "pending", "Session topic")
	sessionAutoCmd.Flags().BoolVar(&sessionAutoJSON, "json", false, "Output as JSON (legacy, use global -j)")
	rootCmd.AddCommand(sessionAutoCmd)
}

// --- session-new ---

var sessionNewCmd = &cobra.Command{
	Use:   "session-new <id> <topic>",
	Short: "Create a new session",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		id := args[0]
		topic := args[1]

		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		_, err = pool.Exec(ctx, `INSERT INTO sessions (id, topic) VALUES ($1, $2)`, id, topic)
		if err != nil {
			return fmt.Errorf("failed to create session: %w", err)
		}

		dir := filepath.Join(sessionsBaseDir, id)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("session created in DB but failed to create directory %s: %w", dir, err)
		}

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"session_id": id, "topic": topic, "directory": dir,
			})
		}
		fmt.Printf("Session %q created with topic: %s\n", id, topic)
		fmt.Printf("Directory: %s\n", dir)
		return nil
	},
}

// --- session-auto ---

var sessionAutoCmd = &cobra.Command{
	Use:   "session-auto",
	Short: "Create next session with auto-incremented ID (ctx-YYYYMMDD-NNN)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		today := time.Now().Format("20060102")
		prefix := "ctx-" + today + "-"
		pattern := prefix + `(\d+)`

		var maxSeq int
		err = pool.QueryRow(ctx,
			`SELECT COALESCE(MAX(CAST(SUBSTRING(id FROM $1) AS INTEGER)), 0) FROM sessions WHERE id LIKE $2`,
			pattern, prefix+"%",
		).Scan(&maxSeq)
		if err != nil {
			return fmt.Errorf("failed to query max sequence: %w", err)
		}

		nextSeq := maxSeq + 1
		sessionID := fmt.Sprintf("%s%03d", prefix, nextSeq)

		_, err = pool.Exec(ctx, `INSERT INTO sessions (id, topic) VALUES ($1, $2)`, sessionID, sessionAutoTopic)
		if err != nil {
			return fmt.Errorf("failed to create session: %w", err)
		}

		dir := filepath.Join(sessionsBaseDir, sessionID)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("session created in DB but failed to create directory %s: %w", dir, err)
		}

		// Support both legacy --json flag and global -j
		if sessionAutoJSON || OutputJSON {
			out := map[string]string{
				"session_id": sessionID,
				"directory":  dir,
				"topic":      sessionAutoTopic,
			}
			return json.NewEncoder(os.Stdout).Encode(out)
		}

		fmt.Printf("Session %q created with topic: %s\n", sessionID, sessionAutoTopic)
		fmt.Printf("Directory: %s\n", dir)
		return nil
	},
}

// --- session-list ---

var sessionListCmd = &cobra.Command{
	Use:   "session-list",
	Short: "List all sessions",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		sql := `SELECT id, topic, status, summary, created_at FROM sessions ORDER BY created_at DESC`
		rows, err := pool.Query(ctx, sql)
		if err != nil {
			return fmt.Errorf("query failed: %w", err)
		}
		defer rows.Close()

		type sessionRow struct {
			ID        string  `json:"id"`
			Topic     string  `json:"topic"`
			Status    string  `json:"status"`
			Summary   *string `json:"summary,omitempty"`
			CreatedAt string  `json:"created_at"`
		}

		var sessions []sessionRow
		for rows.Next() {
			var s sessionRow
			var topic *string
			var summary *string
			var createdAt time.Time
			if err := rows.Scan(&s.ID, &topic, &s.Status, &summary, &createdAt); err != nil {
				return fmt.Errorf("scan failed: %w", err)
			}
			s.Topic = deref(topic)
			s.Summary = summary
			s.CreatedAt = createdAt.Format("2006-01-02 15:04")
			sessions = append(sessions, s)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(sessions)
		}

		fmt.Printf("%-20s %-30s %-10s %s\n", "ID", "TOPIC", "STATUS", "CREATED")
		fmt.Println(repeatChar('-', 85))
		for _, s := range sessions {
			fmt.Printf("%-20s %-30s %-10s %s\n",
				truncate(s.ID, 20), truncate(s.Topic, 30), s.Status, s.CreatedAt)
		}
		if len(sessions) == 0 {
			fmt.Println("No sessions found.")
		} else {
			fmt.Printf("\n%d session(s)\n", len(sessions))
		}
		return nil
	},
}

// --- session-close ---

var sessionCloseCmd = &cobra.Command{
	Use:   "session-close <id>",
	Short: "Close a session (mark as closed)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id := args[0]
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		ct, err := pool.Exec(ctx, `UPDATE sessions SET status = 'closed' WHERE id = $1 AND status = 'active'`, id)
		if err != nil {
			return fmt.Errorf("close failed: %w", err)
		}
		if ct.RowsAffected() == 0 {
			return fmt.Errorf("session %s not found or already closed", id)
		}

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"closed": true, "session_id": id,
			})
		}
		fmt.Printf("Session %s closed\n", id)
		return nil
	},
}

// --- session-status ---

var sessionStatusCmd = &cobra.Command{
	Use:   "session-status",
	Short: "Show session status summary",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		type statusCount struct {
			Status string `json:"status"`
			Count  int    `json:"count"`
		}

		rows, err := pool.Query(ctx, `SELECT status, COUNT(*) FROM sessions GROUP BY status ORDER BY status`)
		if err != nil {
			return fmt.Errorf("query failed: %w", err)
		}
		defer rows.Close()

		var counts []statusCount
		total := 0
		for rows.Next() {
			var sc statusCount
			if err := rows.Scan(&sc.Status, &sc.Count); err != nil {
				return fmt.Errorf("scan failed: %w", err)
			}
			counts = append(counts, sc)
			total += sc.Count
		}

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"total":    total,
				"statuses": counts,
			})
		}

		fmt.Println("Session Status Summary")
		fmt.Println(repeatChar('-', 30))
		for _, sc := range counts {
			fmt.Printf("  %-12s %d\n", sc.Status, sc.Count)
		}
		fmt.Printf("  %-12s %d\n", "total", total)
		return nil
	},
}

// --- session-summary ---

var sessionSummaryCmd = &cobra.Command{
	Use:   "session-summary <id> <summary-text>",
	Short: "Set or update the summary for a session",
	Long: `Write a summary to the session's summary column in the database.

  cta-mem session-summary ctx-20260329-001 "Built memory upgrade features"

If the session directory contains a summary.md, you can pipe it:
  cat /path/to/summary.md | cta-mem session-summary ctx-20260329-001 -`,
	Args: cobra.RangeArgs(1, 2),
	RunE: func(cmd *cobra.Command, args []string) error {
		id := args[0]

		var summaryText string
		if len(args) == 2 {
			if args[1] == "-" {
				// Read from stdin
				buf := make([]byte, 0, 4096)
				tmp := make([]byte, 1024)
				for {
					n, err := os.Stdin.Read(tmp)
					if n > 0 {
						buf = append(buf, tmp[:n]...)
					}
					if err != nil {
						break
					}
				}
				summaryText = string(buf)
			} else {
				summaryText = args[1]
			}
		} else {
			return fmt.Errorf("provide summary text as second argument, or pipe with -")
		}

		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		ct, err := pool.Exec(ctx, `UPDATE sessions SET summary = $1 WHERE id = $2`, summaryText, id)
		if err != nil {
			return fmt.Errorf("update failed: %w", err)
		}
		if ct.RowsAffected() == 0 {
			return fmt.Errorf("session %s not found", id)
		}

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"updated": true, "session_id": id, "summary_length": len(summaryText),
			})
		}
		fmt.Printf("Summary updated for session %s (%d chars)\n", id, len(summaryText))
		return nil
	},
}
