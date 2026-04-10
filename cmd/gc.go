package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
)

var gcFix bool

func init() {
	gcCmd.Flags().BoolVar(&gcFix, "fix", false, "Actually delete orphaned memories (default: dry-run)")
	rootCmd.AddCommand(gcCmd)
}

var gcCmd = &cobra.Command{
	Use:   "gc",
	Short: "Garbage collect orphaned and stale memories",
	Long: `Scan for:
  - Orphaned memories: DB records whose file_path no longer exists on disk
  - Stale sessions: sessions with status 'active' but no memories and no recent files
  - Unembedded memories: memories missing vector embeddings
  - Unlinked files: .md files on disk not indexed in the database

Without --fix, runs in dry-run mode (report only).
With --fix, deletes orphaned memories from the database.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		pool, err := getPool(ctx)
		if err != nil {
			return err
		}
		defer pool.Close()

		return runGC(ctx, pool)
	},
}

type gcReport struct {
	Orphaned   []gcOrphan  `json:"orphaned_memories"`
	Stale      []gcStale   `json:"stale_sessions"`
	Unembedded []gcUnembed `json:"unembedded_memories"`
	Unlinked   []string    `json:"unlinked_files"`
	FixApplied bool        `json:"fix_applied"`
	Deleted    int         `json:"deleted_count"`
}

type gcOrphan struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	FilePath string `json:"file_path"`
}

type gcStale struct {
	ID          string `json:"id"`
	Topic       string `json:"topic"`
	MemoryCount int    `json:"memory_count"`
}

type gcUnembed struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func runGC(ctx context.Context, pool *pgxpool.Pool) error {
	report := gcReport{
		Orphaned:   []gcOrphan{},
		Stale:      []gcStale{},
		Unembedded: []gcUnembed{},
		Unlinked:   []string{},
	}

	// 1. Find orphaned memories (file_path set but file doesn't exist)
	rows, err := pool.Query(ctx, `SELECT id, COALESCE(name,''), COALESCE(file_path,'') FROM memories WHERE file_path IS NOT NULL AND file_path != ''`)
	if err != nil {
		return fmt.Errorf("query orphans: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int
		var name, filePath string
		if err := rows.Scan(&id, &name, &filePath); err != nil {
			return fmt.Errorf("scan orphan: %w", err)
		}
		if _, err := os.Stat(filePath); os.IsNotExist(err) {
			report.Orphaned = append(report.Orphaned, gcOrphan{ID: id, Name: name, FilePath: filePath})
		}
	}
	rows.Close()

	// 2. Find stale sessions (active but 0 memories)
	srows, err := pool.Query(ctx, `
		SELECT s.id, COALESCE(s.topic, ''), COUNT(m.id)
		FROM sessions s
		LEFT JOIN memories m ON m.session_id = s.id
		WHERE s.status = 'active'
		GROUP BY s.id, s.topic
		HAVING COUNT(m.id) = 0
	`)
	if err != nil {
		return fmt.Errorf("query stale sessions: %w", err)
	}
	defer srows.Close()

	for srows.Next() {
		var s gcStale
		if err := srows.Scan(&s.ID, &s.Topic, &s.MemoryCount); err != nil {
			return fmt.Errorf("scan stale: %w", err)
		}
		report.Stale = append(report.Stale, s)
	}
	srows.Close()

	// 3. Find unembedded memories
	urows, err := pool.Query(ctx, `SELECT id, COALESCE(name,'') FROM memories WHERE embedding IS NULL ORDER BY id`)
	if err != nil {
		return fmt.Errorf("query unembedded: %w", err)
	}
	defer urows.Close()

	for urows.Next() {
		var u gcUnembed
		if err := urows.Scan(&u.ID, &u.Name); err != nil {
			return fmt.Errorf("scan unembedded: %w", err)
		}
		report.Unembedded = append(report.Unembedded, u)
	}
	urows.Close()

	// 4. Find unlinked .md files in session dirs (files not in DB)
	indexedPaths := make(map[string]bool)
	prows, err := pool.Query(ctx, `SELECT file_path FROM memories WHERE file_path IS NOT NULL`)
	if err != nil {
		return fmt.Errorf("query paths: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var p string
		if err := prows.Scan(&p); err != nil {
			return fmt.Errorf("scan path: %w", err)
		}
		indexedPaths[p] = true
	}
	prows.Close()

	// Walk session directories for unlinked files
	sessDir := sessionsBaseDir
	if entries, err := os.ReadDir(sessDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			subDir := sessDir + "/" + entry.Name()
			subEntries, err := os.ReadDir(subDir)
			if err != nil {
				continue
			}
			for _, f := range subEntries {
				if f.IsDir() || !isMarkdown(f.Name()) || f.Name() == "MEMORY.md" {
					continue
				}
				fullPath := subDir + "/" + f.Name()
				if !indexedPaths[fullPath] {
					report.Unlinked = append(report.Unlinked, fullPath)
				}
			}
		}
	}

	// Apply fixes if requested
	if gcFix && len(report.Orphaned) > 0 {
		report.FixApplied = true
		for _, o := range report.Orphaned {
			_, err := pool.Exec(ctx, `DELETE FROM memories WHERE id = $1`, o.ID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to delete orphan #%d: %v\n", o.ID, err)
			} else {
				report.Deleted++
			}
		}
	}

	if OutputJSON {
		return json.NewEncoder(os.Stdout).Encode(report)
	}

	// Human-readable output
	fmt.Println("=== CTA Memory GC Report ===")
	fmt.Println()

	fmt.Printf("Orphaned memories (file deleted): %d\n", len(report.Orphaned))
	for _, o := range report.Orphaned {
		fmt.Printf("  #%-4d %-30s  %s\n", o.ID, o.Name, o.FilePath)
	}

	fmt.Printf("\nStale sessions (active, 0 memories): %d\n", len(report.Stale))
	for _, s := range report.Stale {
		fmt.Printf("  %-20s  %s\n", s.ID, s.Topic)
	}

	fmt.Printf("\nUnembedded memories: %d\n", len(report.Unembedded))
	for _, u := range report.Unembedded {
		fmt.Printf("  #%-4d %s\n", u.ID, u.Name)
	}

	fmt.Printf("\nUnlinked .md files (not in DB): %d\n", len(report.Unlinked))
	for _, f := range report.Unlinked {
		fmt.Printf("  %s\n", f)
	}

	if gcFix {
		fmt.Printf("\n--- Fix applied: %d orphaned memories deleted ---\n", report.Deleted)
	} else if len(report.Orphaned) > 0 {
		fmt.Printf("\n--- Dry run. Use --fix to delete orphaned memories ---\n")
	}

	return nil
}

func isMarkdown(name string) bool {
	l := len(name)
	return l > 3 && (name[l-3:] == ".md" || name[l-3:] == ".MD")
}
