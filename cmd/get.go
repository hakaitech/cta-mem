package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(getCmd)
}

var getCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Get full memory by ID",
	Args:  cobra.ExactArgs(1),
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

		sql := `
			SELECT id, session_id, name, type, description, content,
			       file_path, tags, created_at, updated_at,
			       (embedding IS NOT NULL) AS has_embedding
			FROM memories
			WHERE id = $1
		`

		type memoryFull struct {
			ID           int      `json:"id"`
			SessionID    *string  `json:"session_id,omitempty"`
			Name         string   `json:"name"`
			Type         string   `json:"type"`
			Description  *string  `json:"description,omitempty"`
			Content      string   `json:"content"`
			FilePath     *string  `json:"file_path,omitempty"`
			Tags         []string `json:"tags,omitempty"`
			CreatedAt    string   `json:"created_at"`
			UpdatedAt    string   `json:"updated_at"`
			HasEmbedding bool     `json:"has_embedding"`
		}

		var m memoryFull
		var createdAt, updatedAt time.Time
		err = pool.QueryRow(ctx, sql, id).Scan(
			&m.ID, &m.SessionID, &m.Name, &m.Type,
			&m.Description, &m.Content, &m.FilePath, &m.Tags,
			&createdAt, &updatedAt, &m.HasEmbedding,
		)
		if err != nil {
			return fmt.Errorf("memory #%d not found: %w", id, err)
		}
		m.CreatedAt = createdAt.Format(time.RFC3339)
		m.UpdatedAt = updatedAt.Format(time.RFC3339)

		if OutputJSON {
			return json.NewEncoder(os.Stdout).Encode(m)
		}

		fmt.Printf("ID:          %d\n", m.ID)
		fmt.Printf("Name:        %s\n", m.Name)
		fmt.Printf("Type:        %s\n", m.Type)
		fmt.Printf("Session:     %s\n", deref(m.SessionID))
		fmt.Printf("Description: %s\n", deref(m.Description))
		fmt.Printf("File Path:   %s\n", deref(m.FilePath))
		fmt.Printf("Tags:        %s\n", strings.Join(m.Tags, ", "))
		fmt.Printf("Embedded:    %v\n", m.HasEmbedding)
		fmt.Printf("Created:     %s\n", m.CreatedAt)
		fmt.Printf("Updated:     %s\n", m.UpdatedAt)
		fmt.Println("--- Content ---")
		fmt.Println(m.Content)

		return nil
	},
}

func deref(s *string) string {
	if s == nil {
		return "(none)"
	}
	return *s
}
