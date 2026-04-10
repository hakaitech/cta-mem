package cmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var indexSessionID string

func init() {
	indexCmd.Flags().StringVar(&indexSessionID, "session", "", "Session ID to associate with the memory")
	rootCmd.AddCommand(indexCmd)
}

var indexCmd = &cobra.Command{
	Use:   "index <file.md>",
	Short: "Index a markdown file into memory",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		filePath := args[0]
		return indexFile(filePath, indexSessionID)
	},
}

type frontmatter struct {
	Name        string
	Description string
	Type        string
	Tags        []string
}

// parseFrontmatter reads a markdown file and separates YAML frontmatter from content.
func parseFrontmatter(filePath string) (frontmatter, string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return frontmatter{}, "", fmt.Errorf("cannot open file: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)

	var fm frontmatter
	var contentLines []string
	inFrontmatter := false
	frontmatterClosed := false
	firstLine := true
	var fmLines []string

	for scanner.Scan() {
		line := scanner.Text()

		if firstLine {
			firstLine = false
			if strings.TrimSpace(line) == "---" {
				inFrontmatter = true
				continue
			}
		}

		if inFrontmatter && !frontmatterClosed {
			if strings.TrimSpace(line) == "---" {
				frontmatterClosed = true
				continue
			}
			fmLines = append(fmLines, line)
			continue
		}

		contentLines = append(contentLines, line)
	}

	if err := scanner.Err(); err != nil {
		return frontmatter{}, "", fmt.Errorf("error reading file: %w", err)
	}

	// Parse simple YAML key: value pairs from frontmatter lines
	fmMap := make(map[string]string)
	for _, l := range fmLines {
		idx := strings.Index(l, ":")
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(l[:idx])
		val := strings.TrimSpace(l[idx+1:])
		fmMap[key] = val
	}

	fm.Name = fmMap["name"]
	fm.Description = fmMap["description"]
	fm.Type = fmMap["type"]
	if t, ok := fmMap["tags"]; ok {
		// tags might be: [a, b, c] or a, b, c
		t = strings.Trim(t, "[]")
		for _, tag := range strings.Split(t, ",") {
			tag = strings.TrimSpace(tag)
			if tag != "" {
				fm.Tags = append(fm.Tags, tag)
			}
		}
	}

	content := strings.TrimSpace(strings.Join(contentLines, "\n"))
	return fm, content, nil
}

func indexFile(filePath string, sessionID string) error {
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("cannot resolve path: %w", err)
	}

	fm, content, err := parseFrontmatter(absPath)
	if err != nil {
		return err
	}

	if content == "" {
		return fmt.Errorf("file has no content: %s", absPath)
	}

	// Defaults when no frontmatter
	name := fm.Name
	if name == "" {
		base := filepath.Base(absPath)
		name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	memType := fm.Type
	if memType == "" {
		memType = "reference"
	}

	validTypes := map[string]bool{
		"user": true, "feedback": true, "project": true,
		"reference": true, "context": true, "analysis": true,
	}
	if !validTypes[memType] {
		return fmt.Errorf("invalid type %q; must be one of: user, feedback, project, reference, context, analysis", memType)
	}

	ctx := context.Background()
	pool, err := getPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Prepare session_id as a nullable value
	var sessPtr *string
	if sessionID != "" {
		sessPtr = &sessionID
	}

	query := `
		INSERT INTO memories (session_id, name, type, description, content, file_path, tags)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (file_path) DO UPDATE SET
			session_id  = EXCLUDED.session_id,
			name        = EXCLUDED.name,
			type        = EXCLUDED.type,
			description = EXCLUDED.description,
			content     = EXCLUDED.content,
			tags        = EXCLUDED.tags,
			updated_at  = now()
		RETURNING id
	`

	var id int
	err = pool.QueryRow(ctx, query,
		sessPtr, name, memType, fm.Description, content, absPath, fm.Tags,
	).Scan(&id)
	if err != nil {
		return fmt.Errorf("upsert failed: %w", err)
	}

	fmt.Printf("Indexed memory #%d: %s (%s) [%s]\n", id, name, memType, absPath)

	// Fire off background embedding if provider is reachable.
	// The goroutine creates its own pool since the caller's pool is closed on return.
	if isEmbedAvailable() {
		fmt.Println("  -> embedding queued")
		go func() {
			bgCtx := context.Background()
			bgPool, err := getPool(bgCtx)
			if err != nil {
				return
			}
			defer bgPool.Close()
			_ = embedMemory(bgCtx, bgPool, id)
		}()
	}

	return nil
}
