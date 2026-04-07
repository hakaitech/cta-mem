package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var (
	bulkSessionID string
	bulkRecursive bool
)

func init() {
	bulkIndexCmd.Flags().StringVar(&bulkSessionID, "session", "", "Session ID to associate with indexed memories")
	bulkIndexCmd.Flags().BoolVarP(&bulkRecursive, "recursive", "r", false, "Recursively scan subdirectories")
	rootCmd.AddCommand(bulkIndexCmd)
}

var bulkIndexCmd = &cobra.Command{
	Use:   "bulk-index <directory>",
	Short: "Index all .md files in a directory",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := args[0]
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("cannot resolve directory: %w", err)
		}

		indexed := 0
		skipped := 0
		errors := 0

		if bulkRecursive {
			err = filepath.Walk(absDir, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return nil // skip errors
				}
				if info.IsDir() {
					return nil
				}
				if !strings.HasSuffix(strings.ToLower(info.Name()), ".md") {
					return nil
				}
				if strings.EqualFold(info.Name(), "MEMORY.md") {
					skipped++
					return nil
				}

				if err := indexFile(path, bulkSessionID); err != nil {
					fmt.Fprintf(os.Stderr, "Error indexing %s: %v\n", path, err)
					errors++
				} else {
					indexed++
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("walk failed: %w", err)
			}
		} else {
			entries, err := os.ReadDir(absDir)
			if err != nil {
				return fmt.Errorf("cannot read directory: %w", err)
			}

			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				name := entry.Name()
				if !strings.HasSuffix(strings.ToLower(name), ".md") {
					continue
				}
				if strings.EqualFold(name, "MEMORY.md") {
					skipped++
					continue
				}

				filePath := filepath.Join(absDir, name)
				if err := indexFile(filePath, bulkSessionID); err != nil {
					fmt.Fprintf(os.Stderr, "Error indexing %s: %v\n", name, err)
					errors++
				} else {
					indexed++
				}
			}
		}

		fmt.Printf("\nBulk index complete: %d indexed, %d skipped, %d errors\n", indexed, skipped, errors)
		return nil
	},
}
